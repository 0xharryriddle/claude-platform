//! Engine thread: continuous batching over the paged KV cache.
//!
//! One thread owns the model, the `KvCache` and every queue, so the hot path
//! takes no locks. gRPC handlers talk to it through channels (`EngineMsg`).
//! Each step: sweep (backpressure, cancel, timeout) → schedule (decode first,
//! then chunked prefill, preempting when blocks run out) → forward → sample.

use std::collections::{HashMap, VecDeque};
use std::sync::mpsc::{Receiver, RecvTimeoutError, Sender, TryRecvError};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use tokio::sync::{mpsc, oneshot};

use crate::attention::{BatchMeta, SeqMeta};
use crate::kv::{BLOCK_SIZE, BlockHash, BlockId, KvCache, KvEvents, block_hashes};
use crate::model::{ForwardBatch, Model, argmax};

#[derive(Debug, Clone)]
pub struct EngineConfig {
    /// Token budget per step: every decode seq takes 1, the rest goes to prefill chunks.
    pub step_tokens: usize,
    /// Capacity of each request's output channel (backpressure threshold).
    pub out_capacity: usize,
    /// A paused (slow-reader) seq holding KV longer than this is cancelled.
    pub pause_timeout: Duration,
    /// Fraction of the pool kept free when admitting new seqs.
    pub watermark: f32,
}

impl Default for EngineConfig {
    fn default() -> Self {
        Self {
            step_tokens: 256,
            out_capacity: 32,
            pause_timeout: Duration::from_secs(60),
            watermark: 0.05,
        }
    }
}

#[derive(Debug, Clone)]
pub struct GenRequest {
    pub request_id: String,
    pub token_ids: Vec<u32>,
    pub max_tokens: u32,
    pub temperature: f32,
    pub seed: u64,
    /// Remote prefill node; `None` = prefill locally.
    pub prefill_addr: Option<String>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum FinishReason {
    Stop,
    Length,
    Cancelled,
    Error,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct FinishInfo {
    pub reason: FinishReason,
    pub prompt_tokens: u32,
    /// Tokens served from the prefix cache at the latest (re)admission.
    pub cached_tokens: u32,
    pub output_tokens: u32,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum GenEvent {
    Token(u32),
    Finish(FinishInfo),
}

/// Ask a prefill node for the KV of `token_ids` (the prompt minus its last token).
#[derive(Debug, Clone)]
pub struct PrefillJob {
    pub seq_id: u64,
    pub addr: String,
    pub token_ids: Vec<u32>,
    /// Block indices (within the sequence) the decode node does not have.
    pub missing_blocks: Vec<u32>,
}

/// Prefill reply stream: `(block index, block data)`. Capacity must be ≥ the
/// number of requested blocks; the engine never blocks on it.
pub type PrefillOut = mpsc::Sender<anyhow::Result<(u32, Vec<f32>)>>;

pub enum EngineMsg {
    Generate {
        req: GenRequest,
        out: mpsc::Sender<GenEvent>,
    },
    Prefill {
        token_ids: Vec<u32>,
        missing_blocks: Vec<u32>,
        out: PrefillOut,
    },
    KvReady {
        seq_id: u64,
        blocks: Vec<(u32, Vec<f32>)>,
    },
    KvFailed {
        seq_id: u64,
    },
    Stats(oneshot::Sender<StatsSnapshot>),
}

/// Mirrors proto `NodeStats`.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct StatsSnapshot {
    pub steps: u64,
    pub schedule_us: u64,
    pub gather_us: u64,
    pub compute_us: u64,
    pub sample_us: u64,
    pub prompt_tokens: u64,
    pub cached_tokens: u64,
    pub output_tokens: u64,
    pub running: u32,
    pub paused: u32,
    pub waiting: u32,
}

/// State the engine publishes after every step for the node's KvEvents stream.
#[derive(Default)]
struct Published {
    events: KvEvents,
    snapshot: Vec<BlockHash>,
    queue_tokens: u32,
    free_blocks: u32,
}

#[derive(Clone)]
pub struct EngineHandle {
    pub tx: Sender<EngineMsg>,
    shared: Arc<Mutex<Published>>,
    out_capacity: usize,
}

impl EngineHandle {
    /// Queue a request; returns its token stream.
    pub fn generate(&self, req: GenRequest) -> anyhow::Result<mpsc::Receiver<GenEvent>> {
        let (out, rx) = mpsc::channel(self.out_capacity);
        self.tx
            .send(EngineMsg::Generate { req, out })
            .map_err(|_| anyhow::anyhow!("engine stopped"))?;
        Ok(rx)
    }

    pub async fn stats(&self) -> anyhow::Result<StatsSnapshot> {
        let (tx, rx) = oneshot::channel();
        self.tx
            .send(EngineMsg::Stats(tx))
            .map_err(|_| anyhow::anyhow!("engine stopped"))?;
        Ok(rx.await?)
    }

    /// Block hashes stored/removed since the last call.
    // ponytail: one shared queue, so exactly one consumer (one gateway); fan out per subscriber if that changes
    pub fn drain_kv_events(&self) -> KvEvents {
        std::mem::take(&mut self.lock().events)
    }

    /// Every block hash currently in the prefix cache.
    pub fn snapshot(&self) -> Vec<BlockHash> {
        self.lock().snapshot.clone()
    }

    /// Outstanding work in tokens (uncomputed prompt + remaining decode).
    pub fn queue_tokens(&self) -> u32 {
        self.lock().queue_tokens
    }

    pub fn free_blocks(&self) -> u32 {
        self.lock().free_blocks
    }

    fn lock(&self) -> std::sync::MutexGuard<'_, Published> {
        self.shared.lock().expect("engine state lock poisoned")
    }
}

pub fn spawn_engine(
    model: Box<dyn Model>,
    kv: KvCache,
    cfg: EngineConfig,
    prefill_jobs: mpsc::UnboundedSender<PrefillJob>,
) -> EngineHandle {
    let (tx, rx) = std::sync::mpsc::channel();
    let shared = Arc::new(Mutex::new(Published {
        free_blocks: kv.available() as u32,
        ..Default::default()
    }));
    // ≥ 2 so a seq allowed to run can always emit its token *and* a Finish.
    let out_capacity = cfg.out_capacity.max(2);
    let engine = Engine {
        model,
        kv,
        cfg,
        prefill_jobs,
        shared: shared.clone(),
        waiting: VecDeque::new(),
        active: Vec::new(),
        awaiting: HashMap::new(),
        next_id: 0,
        tick: 0,
        stats: StatsSnapshot::default(),
    };
    std::thread::Builder::new()
        .name("engine".into())
        .spawn(move || engine.run(rx))
        .expect("failed to spawn engine thread");
    EngineHandle {
        tx,
        shared,
        out_capacity,
    }
}

fn blocks_for(tokens: usize) -> usize {
    tokens.div_ceil(BLOCK_SIZE)
}

fn micros(d: Duration) -> u64 {
    d.as_micros() as u64
}

/// splitmix64 → uniform f32 in [0, 1).
fn next_f32(state: &mut u64) -> f32 {
    *state = state.wrapping_add(0x9E37_79B9_7F4A_7C15);
    let mut z = *state;
    z = (z ^ (z >> 30)).wrapping_mul(0xBF58_476D_1CE4_E5B9);
    z = (z ^ (z >> 27)).wrapping_mul(0x94D0_49BB_1331_11EB);
    ((z ^ (z >> 31)) >> 40) as f32 / (1u64 << 24) as f32
}

/// Greedy at temperature 0, otherwise softmax(logits / t) with a seeded RNG.
fn sample(logits: &[f32], temperature: f32, rng: &mut u64) -> u32 {
    if temperature <= 0.0 {
        return argmax(logits);
    }
    let max = logits.iter().copied().fold(f32::NEG_INFINITY, f32::max);
    let weights: Vec<f32> = logits
        .iter()
        .map(|x| ((x - max) / temperature).exp())
        .collect();
    let mut r = next_f32(rng) * weights.iter().sum::<f32>();
    for (i, w) in weights.iter().enumerate() {
        r -= w;
        if r <= 0.0 {
            return i as u32;
        }
    }
    (weights.len() - 1) as u32
}

enum Kind {
    Generate {
        out: mpsc::Sender<GenEvent>,
        max_tokens: u32,
        temperature: f32,
        rng: u64,
        prefill_addr: Option<String>,
    },
    /// Prefill-only work for a remote decode node: no sampling, ship blocks at the end.
    Prefill { missing: Vec<u32>, out: PrefillOut },
}

struct Seq {
    id: u64,
    kind: Kind,
    /// Prompt + every generated token. On preemption the output simply stays
    /// here, so recompute treats it as part of the prompt.
    tokens: Vec<u32>,
    prompt_len: u32,
    /// Tokens whose K,V are in `blocks`.
    computed: usize,
    blocks: Vec<BlockId>,
    /// Leading full blocks already registered in the prefix cache.
    committed: usize,
    /// Prefix lookup done for the current admission.
    matched: bool,
    cached: u32,
    output: u32,
    /// Admission order; preemption picks the newest.
    admitted: u64,
    paused_since: Option<Instant>,
    /// Block indices a remote prefill must fill (while awaiting KV).
    remote: Option<Vec<u32>>,
}

impl Seq {
    fn remaining(&self) -> usize {
        self.tokens.len() - self.computed
    }

    fn decode_left(&self) -> usize {
        match &self.kind {
            Kind::Generate { max_tokens, .. } => (*max_tokens - self.output) as usize,
            Kind::Prefill { .. } => 0,
        }
    }

    fn closed(&self) -> bool {
        match &self.kind {
            Kind::Generate { out, .. } => out.is_closed(),
            Kind::Prefill { out, .. } => out.is_closed(),
        }
    }

    /// Output channel too full to take a token + Finish.
    fn blocked(&self) -> bool {
        matches!(&self.kind, Kind::Generate { out, .. } if out.capacity() < 2)
    }

    /// Give back every block and start over (preemption / failed remote prefill).
    fn reset(&mut self, kv: &mut KvCache) {
        release(kv, &self.blocks);
        self.blocks.clear();
        self.computed = 0;
        self.committed = 0;
        self.matched = false;
        self.paused_since = None;
        self.remote = None;
    }
}

/// Release tail-first so that, among blocks entering the LRU together, the
/// prefix blocks (the most reusable ones) are evicted last.
fn release(kv: &mut KvCache, blocks: &[BlockId]) {
    let rev: Vec<BlockId> = blocks.iter().rev().copied().collect();
    kv.release(&rev);
}

fn finish(kv: &mut KvCache, s: Seq, reason: FinishReason) {
    release(kv, &s.blocks);
    match (&s.kind, reason) {
        (_, FinishReason::Cancelled) => {}
        (Kind::Generate { out, .. }, _) => {
            let _ = out.try_send(GenEvent::Finish(FinishInfo {
                reason,
                prompt_tokens: s.prompt_len,
                cached_tokens: s.cached,
                output_tokens: s.output,
            }));
        }
        (Kind::Prefill { out, .. }, FinishReason::Error) => {
            let _ = out.try_send(Err(anyhow::anyhow!("prefill failed")));
        }
        (Kind::Prefill { .. }, _) => {}
    }
}

/// Register blocks that became full since the last call.
fn commit_blocks(kv: &mut KvCache, s: &mut Seq) {
    let full = s.computed / BLOCK_SIZE;
    if full > s.committed {
        let hashes = block_hashes(&s.tokens[..full * BLOCK_SIZE]);
        for (&b, &h) in s.blocks[s.committed..full]
            .iter()
            .zip(&hashes[s.committed..])
        {
            kv.commit_full(b, h);
        }
        s.committed = full;
    }
}

struct Engine {
    model: Box<dyn Model>,
    kv: KvCache,
    cfg: EngineConfig,
    prefill_jobs: mpsc::UnboundedSender<PrefillJob>,
    shared: Arc<Mutex<Published>>,
    /// Not yet admitted (new, preempted at the front, failed remote prefill).
    waiting: VecDeque<Seq>,
    /// Admitted: running, or paused when its reader is slow.
    active: Vec<Seq>,
    /// Blocks allocated, waiting for a remote prefill to fill them.
    awaiting: HashMap<u64, Seq>,
    next_id: u64,
    tick: u64,
    stats: StatsSnapshot,
}

impl Engine {
    fn run(mut self, rx: Receiver<EngineMsg>) {
        let mut busy = false;
        loop {
            if !busy {
                match rx.recv_timeout(Duration::from_millis(5)) {
                    Ok(m) => self.on_msg(m),
                    Err(RecvTimeoutError::Timeout) => {}
                    Err(RecvTimeoutError::Disconnected) => return,
                }
            }
            loop {
                match rx.try_recv() {
                    Ok(m) => self.on_msg(m),
                    Err(TryRecvError::Empty) => break,
                    Err(TryRecvError::Disconnected) => return,
                }
            }
            busy = self.step();
            self.publish();
        }
    }

    fn on_msg(&mut self, msg: EngineMsg) {
        match msg {
            EngineMsg::Generate { req, out } => self.on_generate(req, out),
            EngineMsg::Prefill {
                token_ids,
                missing_blocks,
                out,
            } => self.on_prefill(token_ids, missing_blocks, out),
            EngineMsg::KvReady { seq_id, blocks } => self.on_kv_ready(seq_id, blocks),
            EngineMsg::KvFailed { seq_id } => {
                if let Some(s) = self.awaiting.remove(&seq_id) {
                    self.fall_back_local(s);
                }
            }
            EngineMsg::Stats(tx) => {
                let _ = tx.send(self.snapshot_stats());
            }
        }
    }

    fn new_seq(&mut self, kind: Kind, tokens: Vec<u32>) -> Seq {
        self.next_id += 1;
        Seq {
            id: self.next_id,
            kind,
            prompt_len: tokens.len() as u32,
            tokens,
            computed: 0,
            blocks: Vec::new(),
            committed: 0,
            matched: false,
            cached: 0,
            output: 0,
            admitted: 0,
            paused_since: None,
            remote: None,
        }
    }

    /// Requests that could never run fail fast instead of waiting forever.
    fn invalid(&self, tokens: &[u32], max_len: usize) -> bool {
        let vocab = self.model.config().vocab_size;
        tokens.is_empty()
            || tokens.iter().any(|&t| t as usize >= vocab)
            || blocks_for(max_len) > self.kv.num_blocks()
    }

    fn on_generate(&mut self, req: GenRequest, out: mpsc::Sender<GenEvent>) {
        let max_len = req.token_ids.len() + req.max_tokens as usize;
        let bad = req.max_tokens == 0 || self.invalid(&req.token_ids, max_len);
        let kind = Kind::Generate {
            out,
            max_tokens: req.max_tokens,
            temperature: req.temperature,
            rng: req.seed,
            prefill_addr: req.prefill_addr,
        };
        let s = self.new_seq(kind, req.token_ids);
        if bad {
            finish(&mut self.kv, s, FinishReason::Error);
        } else {
            self.waiting.push_back(s);
        }
    }

    fn on_prefill(&mut self, token_ids: Vec<u32>, missing: Vec<u32>, out: PrefillOut) {
        let total = blocks_for(token_ids.len()) as u32;
        let bad = self.invalid(&token_ids, token_ids.len()) || missing.iter().any(|&i| i >= total);
        let s = self.new_seq(Kind::Prefill { missing, out }, token_ids);
        if bad {
            finish(&mut self.kv, s, FinishReason::Error);
        } else {
            self.waiting.push_back(s);
        }
    }

    fn on_kv_ready(&mut self, seq_id: u64, blocks: Vec<(u32, Vec<f32>)>) {
        let Some(mut s) = self.awaiting.remove(&seq_id) else {
            return; // cancelled meanwhile
        };
        let want = s.remote.take().unwrap_or_default();
        let floats = self.kv.layout().block_floats();
        let valid = blocks.len() == want.len()
            && blocks
                .iter()
                .zip(&want)
                .all(|((idx, data), w)| idx == w && data.len() == floats);
        if !valid {
            self.fall_back_local(s);
            return;
        }
        for (idx, data) in &blocks {
            self.kv
                .block_data_mut(s.blocks[*idx as usize])
                .copy_from_slice(data);
        }
        s.computed = s.tokens.len() - 1; // the last token is computed here for logits
        commit_blocks(&mut self.kv, &mut s);
        self.tick += 1;
        s.admitted = self.tick;
        self.active.push(s);
    }

    fn fall_back_local(&mut self, mut s: Seq) {
        s.reset(&mut self.kv);
        self.waiting.push_front(s);
    }

    fn snapshot_stats(&self) -> StatsSnapshot {
        let paused = self
            .active
            .iter()
            .filter(|s| s.paused_since.is_some())
            .count() as u32;
        StatsSnapshot {
            running: self.active.len() as u32 - paused,
            paused,
            waiting: (self.waiting.len() + self.awaiting.len()) as u32,
            ..self.stats.clone()
        }
    }

    fn publish(&mut self) {
        let ev = self.kv.drain_events();
        let queue: usize = self
            .waiting
            .iter()
            .chain(self.awaiting.values())
            .chain(&self.active)
            .map(|s| s.remaining() + s.decode_left())
            .sum();
        let mut p = self.shared.lock().expect("engine state lock poisoned");
        if !ev.stored.is_empty() || !ev.removed.is_empty() {
            p.events.stored.extend(ev.stored);
            p.events.removed.extend(ev.removed);
            p.snapshot = self.kv.snapshot_hashes();
        }
        p.queue_tokens = queue as u32;
        p.free_blocks = self.kv.available() as u32;
    }

    fn find(&self, id: u64) -> Option<usize> {
        self.active.iter().position(|s| s.id == id)
    }

    /// One scheduler step. Returns false when there was nothing to compute.
    fn step(&mut self) -> bool {
        let t0 = Instant::now();
        self.sweep(t0);
        let mut budget = self.cfg.step_tokens;
        let mut chosen: Vec<(u64, usize)> = Vec::new();
        // decode seqs (1 token left) first, then in-progress prefills, oldest first
        let mut order: Vec<(bool, u64, u64)> = self
            .active
            .iter()
            .filter(|s| s.paused_since.is_none())
            .map(|s| (s.remaining() > 1, s.admitted, s.id))
            .collect();
        order.sort_unstable();
        for (_, _, id) in order {
            if budget == 0 {
                break;
            }
            let Some(i) = self.find(id) else { continue }; // preempted this step
            let n = self.active[i].remaining().min(budget);
            if self.grow(id, n, &chosen) {
                chosen.push((id, n));
                budget -= n;
            }
        }
        while budget > 0 && self.admit(&mut budget, &mut chosen) {}
        let t1 = Instant::now();
        self.stats.schedule_us += micros(t1 - t0);
        if chosen.is_empty() {
            return false;
        }
        self.run_batch(&chosen, t1);
        true
    }

    /// Drop cancelled seqs, pause slow readers, time out long pauses.
    fn sweep(&mut self, now: Instant) {
        let timeout = self.cfg.pause_timeout;
        let mut i = 0;
        while i < self.active.len() {
            let s = &mut self.active[i];
            let expired =
                s.blocked() && now.duration_since(*s.paused_since.get_or_insert(now)) > timeout;
            if s.closed() || expired {
                let s = self.active.remove(i);
                finish(&mut self.kv, s, FinishReason::Cancelled);
                continue;
            }
            if !s.blocked() {
                s.paused_since = None;
            }
            i += 1;
        }
        let (gone, keep): (Vec<Seq>, Vec<Seq>) = self.waiting.drain(..).partition(Seq::closed);
        self.waiting = keep.into();
        gone.into_iter()
            .for_each(|s| finish(&mut self.kv, s, FinishReason::Cancelled));
        let gone: Vec<u64> = self
            .awaiting
            .values()
            .filter(|s| s.closed())
            .map(|s| s.id)
            .collect();
        for id in gone {
            let s = self.awaiting.remove(&id).expect("id from awaiting");
            finish(&mut self.kv, s, FinishReason::Cancelled);
        }
    }

    /// Make sure active seq `id` has blocks for `n` more tokens, preempting if needed.
    fn grow(&mut self, id: u64, n: usize, chosen: &[(u64, usize)]) -> bool {
        loop {
            let i = self.find(id).expect("grow on active seq");
            let s = &self.active[i];
            let need = blocks_for(s.computed + n).saturating_sub(s.blocks.len());
            if need == 0 {
                return true;
            }
            if let Some(b) = self.kv.allocate(need) {
                self.active[i].blocks.extend(b);
                return true;
            }
            let Some(v) = self.victim(s.admitted, chosen) else {
                return false; // nothing newer to evict; try again next step
            };
            let mut victim = self.active.remove(v);
            victim.reset(&mut self.kv);
            self.waiting.push_front(victim);
        }
    }

    /// Longest-paused seq first, else the most recently admitted running seq
    /// that is newer than the requester and not already in this batch.
    fn victim(&self, admitted: u64, chosen: &[(u64, usize)]) -> Option<usize> {
        let paused = self
            .active
            .iter()
            .enumerate()
            .filter(|(_, s)| s.paused_since.is_some())
            .min_by_key(|(_, s)| s.paused_since)
            .map(|(j, _)| j);
        paused.or_else(|| {
            self.active
                .iter()
                .enumerate()
                .filter(|(_, s)| {
                    s.paused_since.is_none()
                        && s.admitted > admitted
                        && !chosen.iter().any(|c| c.0 == s.id)
                })
                .max_by_key(|(_, s)| s.admitted)
                .map(|(j, _)| j)
        })
    }

    /// Admit the first waiting seq whose reader can take output. Returns false
    /// when nothing more can be admitted this step.
    fn admit(&mut self, budget: &mut usize, chosen: &mut Vec<(u64, usize)>) -> bool {
        let Some(w) = self.waiting.iter().position(|s| !s.blocked()) else {
            return false;
        };
        // keep a watermark free for running seqs, unless the pool is otherwise idle
        let reserve = if self.active.is_empty() && self.awaiting.is_empty() {
            0
        } else {
            (self.cfg.watermark * self.kv.num_blocks() as f32) as usize
        };
        let s = &mut self.waiting[w];
        if !s.matched {
            s.matched = true;
            // never match the last token: it must be computed to produce logits
            let hits = self
                .kv
                .match_prefix(&block_hashes(&s.tokens[..s.tokens.len() - 1]));
            s.computed = hits.len() * BLOCK_SIZE;
            s.committed = hits.len();
            s.blocks = hits;
            s.cached = s.computed as u32;
            self.stats.prompt_tokens += s.tokens.len() as u64;
            self.stats.cached_tokens += s.computed as u64;
        }
        let remote = match &mut s.kind {
            Kind::Generate { prefill_addr, .. } if s.tokens.len() - 1 > s.computed => {
                prefill_addr.take()
            }
            _ => None,
        };
        if let Some(addr) = remote {
            return self.send_to_prefill(w, addr, reserve);
        }
        let n = s.remaining().min(*budget);
        let need = blocks_for(s.computed + n).saturating_sub(s.blocks.len());
        if self.kv.available() < need + reserve {
            return false;
        }
        let mut s = self.waiting.remove(w).expect("index from position");
        s.blocks
            .extend(self.kv.allocate(need).expect("checked available"));
        self.tick += 1;
        s.admitted = self.tick;
        chosen.push((s.id, n));
        *budget -= n;
        self.active.push(s);
        true
    }

    /// Allocate blocks for the uncached prompt (minus its last token) and hand
    /// the job to the prefill worker; the seq waits in `awaiting` for `KvReady`.
    fn send_to_prefill(&mut self, w: usize, addr: String, reserve: usize) -> bool {
        let s = &mut self.waiting[w];
        let upto = s.tokens.len() - 1;
        let total = blocks_for(upto);
        let need = total - s.blocks.len();
        if self.kv.available() < need + reserve {
            // put the address back so the next attempt still goes remote
            if let Kind::Generate { prefill_addr, .. } = &mut s.kind {
                *prefill_addr = Some(addr);
            }
            return false;
        }
        s.blocks
            .extend(self.kv.allocate(need).expect("checked available"));
        let missing: Vec<u32> = (s.committed as u32..total as u32).collect();
        s.remote = Some(missing.clone());
        let job = PrefillJob {
            seq_id: s.id,
            addr,
            token_ids: s.tokens[..upto].to_vec(),
            missing_blocks: missing,
        };
        let s = self.waiting.remove(w).expect("index from position");
        if self.prefill_jobs.send(job).is_err() {
            self.fall_back_local(s); // no worker: prefill here
        } else {
            self.awaiting.insert(s.id, s);
        }
        true
    }

    fn run_batch(&mut self, chosen: &[(u64, usize)], t1: Instant) {
        let mut batch = ForwardBatch {
            tokens: Vec::new(),
            positions: Vec::new(),
            meta: BatchMeta { seqs: Vec::new() },
        };
        for &(id, n) in chosen {
            let s = &self.active[self.find(id).expect("chosen seq is active")];
            let span = s.computed..s.computed + n;
            batch.meta.seqs.push(SeqMeta {
                q_start: batch.tokens.len(),
                q_len: n,
                ctx_len: span.end,
                block_table: s.blocks.clone(),
            });
            batch.tokens.extend_from_slice(&s.tokens[span.clone()]);
            batch.positions.extend(span.map(|p| p as u32));
        }
        let t2 = Instant::now();
        self.stats.gather_us += micros(t2 - t1);
        let result = self.model.forward(&batch, &mut self.kv);
        let t3 = Instant::now();
        self.stats.compute_us += micros(t3 - t2);
        match result {
            Ok(rows) => {
                for (&(id, n), row) in chosen.iter().zip(rows) {
                    self.advance(id, n, &row);
                }
            }
            Err(e) => {
                eprintln!("engine: forward failed: {e:#}");
                for &(id, _) in chosen {
                    let s = self
                        .active
                        .remove(self.find(id).expect("chosen seq is active"));
                    finish(&mut self.kv, s, FinishReason::Error);
                }
            }
        }
        self.stats.sample_us += micros(t3.elapsed());
        self.stats.steps += 1;
    }

    /// Account `n` computed tokens; at the end of the prompt, sample or ship blocks.
    fn advance(&mut self, id: u64, n: usize, logits: &[f32]) {
        let eos = self.model.config().eos_token_id;
        let i = self.find(id).expect("chosen seq is active");
        let s = &mut self.active[i];
        s.computed += n;
        commit_blocks(&mut self.kv, s);
        if s.computed < s.tokens.len() {
            return; // mid-prompt chunk: logits unused
        }
        let done = match &mut s.kind {
            Kind::Prefill { missing, out } => {
                for &idx in missing.iter() {
                    let data = self.kv.block_data(s.blocks[idx as usize]).to_vec();
                    let _ = out.try_send(Ok((idx, data)));
                }
                Some(FinishReason::Stop)
            }
            Kind::Generate {
                out,
                max_tokens,
                temperature,
                rng,
                ..
            } => {
                let tok = sample(logits, *temperature, rng);
                if tok == eos {
                    Some(FinishReason::Stop)
                } else {
                    let _ = out.try_send(GenEvent::Token(tok));
                    s.output += 1;
                    s.tokens.push(tok);
                    self.stats.output_tokens += 1;
                    (s.output >= *max_tokens).then_some(FinishReason::Length)
                }
            }
        };
        if let Some(reason) = done {
            let s = self.active.remove(i);
            finish(&mut self.kv, s, reason);
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::model::FakeModel;
    use tokio::time::timeout;

    const VOCAB: u32 = 100_000;
    const EOS: u32 = VOCAB - 1;
    const BLOCK_FLOATS: usize = 2 * BLOCK_SIZE * 4; // fake model: 1 layer, 1 kv head, d = 4

    fn start(
        blocks: usize,
        cfg: EngineConfig,
    ) -> (EngineHandle, mpsc::UnboundedReceiver<PrefillJob>) {
        let model = FakeModel::new(VOCAB, EOS);
        let kv = KvCache::new(blocks, model.config().kv_layout(), true);
        let (jobs, jobs_rx) = mpsc::unbounded_channel();
        (spawn_engine(Box::new(model), kv, cfg, jobs), jobs_rx)
    }

    fn req(id: &str, token_ids: Vec<u32>, max_tokens: u32) -> GenRequest {
        GenRequest {
            request_id: id.into(),
            token_ids,
            max_tokens,
            temperature: 0.0,
            seed: 0,
            prefill_addr: None,
        }
    }

    fn range(a: u32, b: u32) -> Vec<u32> {
        (a..b).collect()
    }

    async fn collect(mut rx: mpsc::Receiver<GenEvent>) -> (Vec<u32>, Option<FinishInfo>) {
        let mut toks = Vec::new();
        let run = async {
            while let Some(ev) = rx.recv().await {
                match ev {
                    GenEvent::Token(t) => toks.push(t),
                    GenEvent::Finish(f) => return Some(f),
                }
            }
            None
        };
        let fin = timeout(Duration::from_secs(10), run)
            .await
            .expect("stream timed out");
        (toks, fin)
    }

    async fn wait_until(h: &EngineHandle, ok: impl Fn(&StatsSnapshot, u32) -> bool) {
        for _ in 0..400 {
            let s = h.stats().await.unwrap();
            if ok(&s, h.free_blocks()) {
                return;
            }
            tokio::time::sleep(Duration::from_millis(5)).await;
        }
        panic!("condition not reached: {:?}", h.stats().await.unwrap());
    }

    #[tokio::test]
    async fn streams_tokens_and_finishes_length() {
        let (h, _j) = start(16, EngineConfig::default());
        let (toks, fin) = collect(h.generate(req("a", vec![1, 2, 3], 5)).unwrap()).await;
        assert_eq!(toks, vec![4, 5, 6, 7, 8]);
        let fin = fin.unwrap();
        assert_eq!(fin.reason, FinishReason::Length);
        assert_eq!((fin.prompt_tokens, fin.output_tokens), (3, 5));
    }

    #[tokio::test]
    async fn stops_on_eos() {
        let (h, _j) = start(16, EngineConfig::default());
        let (toks, fin) = collect(h.generate(req("a", vec![EOS - 3], 10)).unwrap()).await;
        assert_eq!(toks, vec![EOS - 2, EOS - 1]);
        assert_eq!(fin.unwrap().reason, FinishReason::Stop);
    }

    #[tokio::test]
    async fn second_request_hits_cache() {
        let (h, _j) = start(32, EngineConfig::default());
        let (_, first) = collect(h.generate(req("a", range(0, 40), 2)).unwrap()).await;
        let (toks, second) = collect(h.generate(req("b", range(0, 40), 2)).unwrap()).await;
        assert_eq!(first.unwrap().cached_tokens, 0);
        assert_eq!(second.unwrap().cached_tokens, 32);
        assert_eq!(toks, vec![40, 41]);
    }

    #[tokio::test]
    async fn exact_multiple_prompt_hits_cache() {
        // The last prompt token is always recomputed to get logits, so a 32-token
        // prompt can reuse only its first full block.
        let (h, _j) = start(32, EngineConfig::default());
        collect(h.generate(req("a", range(0, 32), 2)).unwrap()).await;
        let (_, fin) = collect(h.generate(req("b", range(0, 32), 2)).unwrap()).await;
        assert_eq!(fin.unwrap().cached_tokens, 16);
    }

    #[tokio::test]
    async fn slow_reader_paused_others_progress() {
        let (h, _j) = start(64, EngineConfig::default());
        let _slow = h.generate(req("slow", range(0, 4), 100)).unwrap();
        let (toks, fin) = collect(h.generate(req("fast", range(1000, 1004), 5)).unwrap()).await;
        assert_eq!(toks, range(1004, 1009));
        assert_eq!(fin.unwrap().reason, FinishReason::Length);
        wait_until(&h, |s, _| s.paused == 1).await;
    }

    #[tokio::test]
    async fn pool_full_preempts_and_recomputes() {
        // 3 seqs × 4 blocks each > 9-block pool: the newest gets preempted, then
        // resumes by recomputing, reusing whatever full blocks survived in the LRU.
        let (h, _j) = start(9, EngineConfig::default());
        let rx: Vec<_> = [0u32, 1000, 2000]
            .iter()
            .map(|&p| h.generate(req("p", range(p, p + 16), 40)).unwrap())
            .collect();
        let mut it = rx.into_iter();
        let (a, b, c) = (it.next().unwrap(), it.next().unwrap(), it.next().unwrap());
        let (a, b, c) = tokio::join!(collect(a), collect(b), collect(c));
        for ((toks, fin), p) in [&a, &b, &c].into_iter().zip([0u32, 1000, 2000]) {
            assert_eq!(*toks, range(p + 16, p + 56), "seq {p}");
            assert_eq!(fin.unwrap().reason, FinishReason::Length);
        }
        assert!(
            c.1.unwrap().cached_tokens > 0,
            "preempted seq should hit cache on resume"
        );
    }

    #[tokio::test]
    async fn cancel_on_receiver_drop() {
        let (h, _j) = start(8, EngineConfig::default());
        let mut rx = h.generate(req("a", range(0, 20), 100)).unwrap();
        assert!(matches!(rx.recv().await, Some(GenEvent::Token(_))));
        drop(rx);
        wait_until(&h, |s, free| s.running + s.paused == 0 && free == 8).await;
    }

    #[tokio::test]
    async fn oversized_request_errors() {
        let (h, _j) = start(4, EngineConfig::default());
        let (toks, fin) = collect(h.generate(req("a", range(0, 70), 1)).unwrap()).await;
        assert!(toks.is_empty());
        assert_eq!(fin.unwrap().reason, FinishReason::Error);
    }

    #[tokio::test]
    async fn invalid_token_errors() {
        let (h, _j) = start(4, EngineConfig::default());
        let (_, fin) = collect(h.generate(req("a", vec![VOCAB], 1)).unwrap()).await;
        assert_eq!(fin.unwrap().reason, FinishReason::Error);
    }

    #[tokio::test]
    async fn duplicate_request_ids_ok() {
        let (h, _j) = start(16, EngineConfig::default());
        let x = h.generate(req("same", range(0, 5), 3)).unwrap();
        let y = h.generate(req("same", range(100, 105), 3)).unwrap();
        let ((tx, _), (ty, _)) = tokio::join!(collect(x), collect(y));
        assert_eq!((tx, ty), (range(5, 8), range(105, 108)));
    }

    #[tokio::test]
    async fn pause_timeout_cancels() {
        let cfg = EngineConfig {
            pause_timeout: Duration::from_millis(50),
            ..Default::default()
        };
        let (h, _j) = start(16, cfg);
        let rx = h.generate(req("a", range(0, 4), 100)).unwrap();
        wait_until(&h, |s, _| s.output_tokens > 0).await;
        wait_until(&h, |s, free| s.running + s.paused == 0 && free == 16).await;
        let (toks, fin) = collect(rx).await;
        assert!(fin.is_none(), "timed-out stream ends without Finish");
        assert!(!toks.is_empty() && toks.len() < 100);
    }

    #[tokio::test]
    async fn prefill_msg_returns_requested_blocks() {
        let (h, _j) = start(16, EngineConfig::default());
        let (out, mut rx) = mpsc::channel(8);
        h.tx.send(EngineMsg::Prefill {
            token_ids: range(0, 40),
            missing_blocks: vec![1, 2],
            out,
        })
        .unwrap();
        let mut got = Vec::new();
        while let Some(item) = timeout(Duration::from_secs(5), rx.recv()).await.unwrap() {
            let (idx, data) = item.unwrap();
            assert_eq!(data.len(), BLOCK_FLOATS);
            got.push(idx);
        }
        assert_eq!(got, vec![1, 2]);
    }

    #[tokio::test]
    async fn prefill_msg_rejects_bad_block_index() {
        let (h, _j) = start(16, EngineConfig::default());
        let (out, mut rx) = mpsc::channel(8);
        h.tx.send(EngineMsg::Prefill {
            token_ids: range(0, 20),
            missing_blocks: vec![5],
            out,
        })
        .unwrap();
        assert!(rx.recv().await.unwrap().is_err());
    }

    fn remote_req(prompt: Vec<u32>, max: u32) -> GenRequest {
        GenRequest {
            prefill_addr: Some("http://prefill".into()),
            ..req("r", prompt, max)
        }
    }

    #[tokio::test]
    async fn kv_failed_falls_back_local() {
        let (h, mut jobs) = start(16, EngineConfig::default());
        let rx = h.generate(remote_req(range(0, 40), 3)).unwrap();
        let job = jobs.recv().await.unwrap();
        assert_eq!(job.token_ids, range(0, 39));
        assert_eq!(job.missing_blocks, vec![0, 1, 2]);
        h.tx.send(EngineMsg::KvFailed { seq_id: job.seq_id })
            .unwrap();
        let (toks, fin) = collect(rx).await;
        assert_eq!(toks, range(40, 43));
        assert_eq!(fin.unwrap().reason, FinishReason::Length);
    }

    #[tokio::test]
    async fn kv_ready_completes_remote_seq() {
        let (h, mut jobs) = start(16, EngineConfig::default());
        let rx = h.generate(remote_req(range(0, 40), 3)).unwrap();
        let job = jobs.recv().await.unwrap();
        let blocks = job
            .missing_blocks
            .iter()
            .map(|&i| (i, vec![0.0; BLOCK_FLOATS]))
            .collect();
        h.tx.send(EngineMsg::KvReady {
            seq_id: job.seq_id,
            blocks,
        })
        .unwrap();
        let (toks, _) = collect(rx).await;
        assert_eq!(toks, range(40, 43));
        let s = h.stats().await.unwrap();
        assert_eq!(
            s.steps, 3,
            "remote KV used: only the last prompt token + 2 decodes computed"
        );
    }

    #[tokio::test]
    async fn kv_ready_bad_blocks_falls_back() {
        let (h, mut jobs) = start(16, EngineConfig::default());
        let rx = h.generate(remote_req(range(0, 40), 3)).unwrap();
        let job = jobs.recv().await.unwrap();
        let blocks = vec![(0, vec![0.0; 3])]; // wrong count and wrong length
        h.tx.send(EngineMsg::KvReady {
            seq_id: job.seq_id,
            blocks,
        })
        .unwrap();
        let (toks, _) = collect(rx).await;
        assert_eq!(toks, range(40, 43));
    }

    #[test]
    fn sampling_is_greedy_at_zero_and_seeded_otherwise() {
        let logits = vec![0.1, 2.0, 0.3, 1.9];
        let mut r = 7;
        assert_eq!(sample(&logits, 0.0, &mut r), 1);
        let draw = |seed| {
            let mut r = seed;
            (0..20)
                .map(|_| sample(&logits, 1.0, &mut r))
                .collect::<Vec<_>>()
        };
        assert_eq!(draw(42), draw(42));
        assert!(
            draw(42).iter().any(|&t| t != 1),
            "temperature 1 should not be pure argmax"
        );
    }
}
