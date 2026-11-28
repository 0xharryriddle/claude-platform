//! Gateway role: KV-aware router in front of the decode nodes.
//!
//! One subscriber task per node keeps a hint index (`ClusterIndex`) fed by the
//! node's `KvEvents` stream. Each request is validated, scored against every
//! live node (`alpha * cached_tokens - beta * queue_tokens`), optionally sent
//! through remote prefill, then proxied as a stream to the chosen node.

use std::collections::{HashMap, HashSet};
use std::net::SocketAddr;
use std::pin::Pin;
use std::sync::{Arc, Mutex};
use std::time::Duration;

use anyhow::Context;
use tokio::net::TcpListener;
use tokio::task::JoinHandle;
use tokio_stream::Stream;
use tokio_stream::wrappers::TcpListenerStream;
use tonic::transport::Channel;
use tonic::{Request, Response, Status};

use crate::cli::{Args, Route};
use crate::kv::{BLOCK_SIZE, BlockHash, block_hashes};
use crate::model::{FakeModel, Model, ModelConfig};
use crate::node::{FAKE_VOCAB, KV_EVENT_INTERVAL, hash_from_bytes, with_scheme};
use crate::pb::{self, gateway_server::GatewayServer, node_client::NodeClient};

pub type NodeId = usize;

/// A node silent for this long (no event batch / heartbeat) is treated as down.
const NODE_SILENCE: Duration = Duration::from_millis(KV_EVENT_INTERVAL.as_millis() as u64 * 20);
const BACKOFF_MIN: Duration = Duration::from_millis(100);
const BACKOFF_MAX: Duration = Duration::from_secs(5);

#[derive(Default)]
struct NodeState {
    blocks: HashSet<BlockHash>,
    queue_tokens: u32,
}

/// Hint index of which blocks each node caches. It can lag reality; that only
/// costs a worse routing choice, since every node checks its own cache.
#[derive(Default)]
pub struct ClusterIndex {
    nodes: HashMap<NodeId, NodeState>,
}

impl ClusterIndex {
    /// Apply one event batch; a snapshot replaces the node's whole set.
    pub fn apply(&mut self, node: NodeId, batch: &pb::KvEventBatch) {
        let st = self.nodes.entry(node).or_default();
        if batch.snapshot {
            st.blocks.clear();
        }
        st.blocks
            .extend(batch.stored.iter().filter_map(|b| hash_from_bytes(b)));
        for h in batch.removed.iter().filter_map(|b| hash_from_bytes(b)) {
            st.blocks.remove(&h);
        }
        st.queue_tokens = batch.queue_tokens;
    }

    pub fn remove_node(&mut self, node: NodeId) {
        self.nodes.remove(&node);
    }

    /// Count work we just sent, so a burst between two batches spreads out
    /// instead of piling onto one node. The next batch overwrites it.
    pub fn note_routed(&mut self, node: NodeId, tokens: u32) {
        if let Some(st) = self.nodes.get_mut(&node) {
            st.queue_tokens = st.queue_tokens.saturating_add(tokens);
        }
    }

    /// Leading run of `hashes` the node holds (a prefix hit needs every earlier block).
    pub fn cached_blocks(&self, node: NodeId, hashes: &[BlockHash]) -> usize {
        self.nodes.get(&node).map_or(0, |st| {
            hashes.iter().take_while(|h| st.blocks.contains(h)).count()
        })
    }

    pub fn queue_tokens(&self, node: NodeId) -> u32 {
        self.nodes.get(&node).map_or(0, |st| st.queue_tokens)
    }

    pub fn live_nodes(&self) -> Vec<NodeId> {
        let mut v: Vec<NodeId> = self.nodes.keys().copied().collect();
        v.sort_unstable();
        v
    }
}

/// Pure routing decision. Score mode: highest `alpha*cached - beta*queue`
/// (both in tokens), ties to the lowest id. Rr mode: round robin over live nodes.
pub fn choose_node(
    index: &ClusterIndex,
    hashes: &[BlockHash],
    route: Route,
    alpha: f64,
    beta: f64,
    rr: &mut usize,
) -> Option<NodeId> {
    let live = index.live_nodes();
    if live.is_empty() {
        return None;
    }
    match route {
        Route::Rr => {
            let n = live[*rr % live.len()];
            *rr = rr.wrapping_add(1);
            Some(n)
        }
        Route::Score => {
            let score = |n: NodeId| {
                alpha * (index.cached_blocks(n, hashes) * BLOCK_SIZE) as f64
                    - beta * index.queue_tokens(n) as f64
            };
            live.into_iter()
                .min_by(|&a, &b| score(b).total_cmp(&score(a)).then(a.cmp(&b)))
        }
    }
}

/// Reject requests no node could ever serve, before they cost anything.
pub fn validate(
    req: &pb::GenerateRequest,
    cfg: &ModelConfig,
    kv_blocks: usize,
) -> Result<(), Status> {
    let len = req.token_ids.len();
    let total = len + req.max_tokens as usize;
    if len == 0 {
        return Err(Status::invalid_argument("token_ids is empty"));
    }
    if req.max_tokens == 0 {
        return Err(Status::invalid_argument("max_tokens must be > 0"));
    }
    if let Some(t) = req
        .token_ids
        .iter()
        .find(|&&t| t as usize >= cfg.vocab_size)
    {
        return Err(Status::invalid_argument(format!(
            "token id {t} out of vocabulary ({})",
            cfg.vocab_size
        )));
    }
    if total > cfg.max_position_embeddings {
        return Err(Status::invalid_argument(format!(
            "prompt + max_tokens = {total} exceeds context {}",
            cfg.max_position_embeddings
        )));
    }
    if total.div_ceil(BLOCK_SIZE) > kv_blocks {
        return Err(Status::resource_exhausted(format!(
            "request needs {} KV blocks, a node has {kv_blocks}",
            total.div_ceil(BLOCK_SIZE)
        )));
    }
    Ok(())
}

#[derive(Default)]
struct RouterState {
    index: ClusterIndex,
    rr: usize,
}

struct GatewayService {
    cfg: ModelConfig,
    args: Args,
    clients: Vec<NodeClient<Channel>>,
    state: Arc<Mutex<RouterState>>,
}

fn model_config(args: &Args) -> anyhow::Result<ModelConfig> {
    if args.fake_model {
        Ok(FakeModel::new(FAKE_VOCAB, FAKE_VOCAB - 1).config().clone())
    } else {
        ModelConfig::load(&args.model_dir)
    }
}

/// Bind `args.listen` and serve the gateway; one subscriber task per node.
pub async fn spawn_gateway(args: &Args) -> anyhow::Result<(SocketAddr, JoinHandle<()>)> {
    anyhow::ensure!(
        !args.nodes.is_empty(),
        "--nodes is required for the gateway"
    );
    let cfg = model_config(args)?;
    let state = Arc::new(Mutex::new(RouterState::default()));
    let mut clients = Vec::new();
    for (id, addr) in args.nodes.iter().enumerate() {
        let ch = Channel::from_shared(with_scheme(addr))
            .with_context(|| format!("bad node address {addr}"))?
            .connect_lazy();
        clients.push(NodeClient::new(ch.clone()));
        tokio::spawn(subscribe(id, NodeClient::new(ch), state.clone()));
    }
    let listener = TcpListener::bind(&args.listen)
        .await
        .with_context(|| format!("bind {}", args.listen))?;
    let addr = listener.local_addr()?;
    let svc = GatewayServer::new(GatewayService {
        cfg,
        args: args.clone(),
        clients,
        state,
    });
    let task = tokio::spawn(async move {
        let served = tonic::transport::Server::builder()
            .add_service(svc)
            .serve_with_incoming(TcpListenerStream::new(listener))
            .await;
        if let Err(e) = served {
            eprintln!("gateway {addr}: server stopped: {e}");
        }
    });
    Ok((addr, task))
}

/// Follow one node's KvEvents forever: apply batches, drop the node on error
/// or silence, reconnect with exponential backoff (the node re-sends a snapshot).
async fn subscribe(node: NodeId, mut client: NodeClient<Channel>, state: Arc<Mutex<RouterState>>) {
    let mut backoff = BACKOFF_MIN;
    loop {
        if let Ok(resp) = client.kv_events(pb::Empty {}).await {
            let mut stream = resp.into_inner();
            while let Ok(Ok(Some(batch))) =
                tokio::time::timeout(NODE_SILENCE, stream.message()).await
            {
                backoff = BACKOFF_MIN;
                lock(&state).index.apply(node, &batch);
            }
        }
        lock(&state).index.remove_node(node);
        tokio::time::sleep(backoff).await;
        backoff = (backoff * 2).min(BACKOFF_MAX);
    }
}

fn lock(state: &Mutex<RouterState>) -> std::sync::MutexGuard<'_, RouterState> {
    state.lock().expect("router state lock poisoned")
}

type GrpcStream<T> = Pin<Box<dyn Stream<Item = Result<T, Status>> + Send>>;

#[tonic::async_trait]
impl pb::gateway_server::Gateway for GatewayService {
    type GenerateStream = GrpcStream<pb::GenerateEvent>;

    async fn generate(
        &self,
        request: Request<pb::GenerateRequest>,
    ) -> Result<Response<Self::GenerateStream>, Status> {
        let req = request.into_inner();
        validate(&req, &self.cfg, self.args.kv_blocks)?;
        let len = req.token_ids.len();
        // same rule as the engine: the last token is never served from cache
        let hashes = block_hashes(&req.token_ids[..len - 1]);
        let (node, cached) = {
            let mut st = lock(&self.state);
            let live = st.index.live_nodes();
            if live.is_empty() {
                return Err(Status::unavailable("no live inference node"));
            }
            let limit = self.args.max_queue_tokens as u32;
            if live.iter().all(|&n| st.index.queue_tokens(n) > limit) {
                return Err(Status::resource_exhausted(
                    "all nodes overloaded, retry later",
                ));
            }
            let RouterState { index, rr } = &mut *st;
            let a = &self.args;
            let node = choose_node(index, &hashes, a.route, a.alpha, a.beta, rr)
                .expect("live nodes checked above");
            index.note_routed(node, (len + req.max_tokens as usize) as u32);
            (node, index.cached_blocks(node, &hashes))
        };
        let uncached = len - cached * BLOCK_SIZE;
        let prefill_addr = self
            .args
            .prefill_addr
            .clone()
            .filter(|_| uncached > self.args.prefill_threshold);
        let mut client = self.clients[node].clone();
        let stream = client
            .generate(pb::NodeGenerateRequest {
                req: Some(req),
                prefill_addr,
            })
            .await?
            .into_inner();
        Ok(Response::new(Box::pin(stream)))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::kv::block_hashes;
    use crate::model::FakeModel;
    use crate::model::Model;
    use crate::node::hash_to_bytes;
    use tonic::Code;

    fn batch(
        stored: &[BlockHash],
        removed: &[BlockHash],
        queue: u32,
        snapshot: bool,
    ) -> pb::KvEventBatch {
        pb::KvEventBatch {
            stored: stored.iter().map(|&h| hash_to_bytes(h)).collect(),
            removed: removed.iter().map(|&h| hash_to_bytes(h)).collect(),
            queue_tokens: queue,
            free_blocks: 100,
            snapshot,
        }
    }

    fn hashes() -> Vec<BlockHash> {
        block_hashes(&(0..64).collect::<Vec<u32>>())
    }

    #[test]
    fn choose_prefers_cache() {
        let h = hashes();
        let mut ix = ClusterIndex::default();
        ix.apply(0, &batch(&h[..1], &[], 0, true));
        ix.apply(1, &batch(&h[..3], &[], 0, true));
        assert_eq!(ix.cached_blocks(1, &h), 3);
        assert_eq!(
            choose_node(&ix, &h, Route::Score, 1.0, 1.0, &mut 0),
            Some(1)
        );
    }

    #[test]
    fn choose_penalizes_queue() {
        let h = hashes();
        let mut ix = ClusterIndex::default();
        ix.apply(0, &batch(&[], &[], 0, true));
        ix.apply(1, &batch(&h[..2], &[], 500, true)); // 32 cached tokens vs 500 queued
        assert_eq!(
            choose_node(&ix, &h, Route::Score, 1.0, 1.0, &mut 0),
            Some(0)
        );
    }

    #[test]
    fn ties_go_to_lowest_id() {
        let mut ix = ClusterIndex::default();
        ix.apply(2, &batch(&[], &[], 0, true));
        ix.apply(1, &batch(&[], &[], 0, true));
        assert_eq!(
            choose_node(&ix, &hashes(), Route::Score, 1.0, 1.0, &mut 0),
            Some(1)
        );
    }

    #[test]
    fn rr_cycles() {
        let mut ix = ClusterIndex::default();
        (0..3).for_each(|n| ix.apply(n, &batch(&[], &[], 0, true)));
        let mut rr = 0;
        let got: Vec<_> = (0..4)
            .map(|_| choose_node(&ix, &[], Route::Rr, 1.0, 1.0, &mut rr).unwrap())
            .collect();
        assert_eq!(got, vec![0, 1, 2, 0]);
    }

    #[test]
    fn no_live_node_chooses_none() {
        let ix = ClusterIndex::default();
        assert_eq!(choose_node(&ix, &[], Route::Score, 1.0, 1.0, &mut 0), None);
    }

    #[test]
    fn snapshot_replaces() {
        let h = hashes();
        let mut ix = ClusterIndex::default();
        ix.apply(0, &batch(&h[..3], &[], 0, true));
        ix.apply(0, &batch(&[], &h[..1], 0, false)); // delta: first block evicted
        assert_eq!(ix.cached_blocks(0, &h), 0, "leading run broken");
        ix.apply(0, &batch(&h[..2], &[], 0, true));
        assert_eq!(ix.cached_blocks(0, &h), 2);
        ix.apply(0, &batch(&[], &[], 0, true));
        assert_eq!(ix.cached_blocks(0, &h), 0);
    }

    #[test]
    fn remove_node_clears() {
        let h = hashes();
        let mut ix = ClusterIndex::default();
        ix.apply(0, &batch(&h, &[], 0, true));
        ix.remove_node(0);
        assert!(ix.live_nodes().is_empty());
        assert_eq!(ix.cached_blocks(0, &h), 0);
    }

    #[test]
    fn routed_tokens_count_until_next_batch() {
        let mut ix = ClusterIndex::default();
        ix.apply(0, &batch(&[], &[], 10, true));
        ix.note_routed(0, 40);
        assert_eq!(ix.queue_tokens(0), 50);
        ix.apply(0, &batch(&[], &[], 7, false));
        assert_eq!(ix.queue_tokens(0), 7, "a fresh batch is the truth");
    }

    #[test]
    fn validate_rejects() {
        let cfg = FakeModel::new(100, 99).config().clone(); // vocab 100, max ctx 4096
        let ok = |tokens: Vec<u32>, max| pb::GenerateRequest {
            request_id: "v".into(),
            token_ids: tokens,
            max_tokens: max,
            temperature: 0.0,
            seed: 0,
        };
        assert!(validate(&ok(vec![1, 2], 4), &cfg, 8).is_ok());
        let code = |r| validate(&r, &cfg, 8).unwrap_err().code();
        assert_eq!(code(ok(vec![], 4)), Code::InvalidArgument);
        assert_eq!(code(ok(vec![100], 4)), Code::InvalidArgument);
        assert_eq!(code(ok(vec![1], 0)), Code::InvalidArgument);
        assert_eq!(code(ok(vec![1], 4096)), Code::InvalidArgument);
        assert_eq!(code(ok(vec![1; 100], 100)), Code::ResourceExhausted); // 13 blocks > 8
    }
}
