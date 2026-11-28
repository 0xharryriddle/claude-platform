//! Benchmarks.
//!
//! - Micro: one decode step of attention (1 query token per sequence) for the
//!   gather kernel vs the paged kernel, across context lengths and batch sizes,
//!   reported as time and effective KV bandwidth next to a measured memcpy.
//! - Macro: drive the running cluster through the gateway and report TTFT,
//!   TPOT, throughput, prefix-cache hit rate and the engine step breakdown.
//!
//! Both print a table and append JSON lines to `bench-results.jsonl`.

use std::io::Write;
use std::sync::Arc;
use std::time::{Duration, Instant};

use candle_core::{Device, Tensor};
use serde::Serialize;
use tokio::sync::Semaphore;

use crate::attention::{BatchMeta, SeqMeta, make_attention};
use crate::cli::{Args, AttnKind};
use crate::kv::{BLOCK_SIZE, KvCache, KvLayout};
use crate::node::with_scheme;
use crate::pb::{self, Empty, gateway_client::GatewayClient, node_client::NodeClient};

// Attention shape of SmolLM2-135M; the micro-bench is a synthetic kernel test
// that must run without the weights, so these are not read from config.json.
const Q_HEADS: usize = 9;
const KV_HEADS: usize = 3;
const HEAD_DIM: usize = 64;
const MICRO_CTX: [usize; 5] = [128, 512, 1024, 2048, 4096];
const MICRO_BATCH: [usize; 4] = [1, 4, 16, 32];
const MICRO_BUDGET: Duration = Duration::from_millis(200);

const MACRO_PREFIX: usize = 192;
const MACRO_SUFFIX: usize = 64;
const MACRO_MAX_TOKENS: u32 = 32;
const SLOW_READ_DELAY: Duration = Duration::from_millis(50);
const RESULTS_FILE: &str = "bench-results.jsonl";

#[derive(Debug, Clone, Serialize)]
pub struct MicroResult {
    pub kernel: String,
    pub ctx: usize,
    pub batch: usize,
    pub micros: f64,
    pub gbps: f64,
}

/// Small deterministic PRNG (no `rand` dependency needed).
struct Lcg(u64);

impl Lcg {
    fn next(&mut self) -> u64 {
        self.0 = self
            .0
            .wrapping_mul(6_364_136_223_846_793_005)
            .wrapping_add(1_442_695_040_888_963_407);
        self.0 >> 33
    }

    fn unit(&mut self) -> f64 {
        self.next() as f64 / (1u64 << 31) as f64
    }
}

/// Run both kernels on every (ctx, batch) pair.
pub fn micro(ctxs: &[usize], batches: &[usize]) -> Vec<MicroResult> {
    let layout = KvLayout {
        layers: 1,
        kv_heads: KV_HEADS,
        head_dim: HEAD_DIM,
    };
    let mut out = Vec::new();
    for &ctx in ctxs {
        for &batch in batches {
            let per_seq = ctx.div_ceil(BLOCK_SIZE);
            let mut kv = KvCache::new(per_seq * batch, layout, false);
            let mut rng = Lcg(7);
            for b in 0..(per_seq * batch) as u32 {
                kv.block_data_mut(b)
                    .iter_mut()
                    .for_each(|x| *x = rng.unit() as f32 - 0.5);
            }
            let meta = BatchMeta {
                seqs: (0..batch)
                    .map(|i| SeqMeta {
                        q_start: i,
                        q_len: 1,
                        ctx_len: ctx,
                        block_table: ((i * per_seq) as u32..((i + 1) * per_seq) as u32).collect(),
                    })
                    .collect(),
            };
            let qv: Vec<f32> = (0..batch * Q_HEADS * HEAD_DIM)
                .map(|_| rng.unit() as f32 - 0.5)
                .collect();
            let q = Tensor::from_vec(qv, (batch, Q_HEADS, HEAD_DIM), &Device::Cpu)
                .expect("query tensor");
            let kv_bytes = (batch * ctx * 2 * KV_HEADS * HEAD_DIM * 4) as f64;
            for (name, kind) in [("gather", AttnKind::Gather), ("paged", AttnKind::Paged)] {
                let attn = make_attention(kind, Q_HEADS, KV_HEADS);
                let run = || attn.forward(&q, 0, &meta, &kv).expect("attention forward");
                run(); // warm-up
                let (mut iters, t0) = (0u32, Instant::now());
                while iters < 3 || t0.elapsed() < MICRO_BUDGET {
                    run();
                    iters += 1;
                }
                let secs = t0.elapsed().as_secs_f64() / iters as f64;
                out.push(MicroResult {
                    kernel: name.into(),
                    ctx,
                    batch,
                    micros: secs * 1e6,
                    gbps: kv_bytes / secs / 1e9,
                });
            }
        }
    }
    out
}

/// Measured memory-copy bandwidth: the ceiling a memory-bound kernel can reach.
pub fn memcpy_gbps() -> f64 {
    let n = 16 << 20; // 64 MB of f32
    let src = vec![1.0f32; n];
    let mut dst = vec![0.0f32; n];
    dst.copy_from_slice(&src); // warm-up
    let reps = 5;
    let t0 = Instant::now();
    for _ in 0..reps {
        dst.copy_from_slice(&src);
        std::hint::black_box(&dst);
    }
    // a copy reads and writes every byte
    (2 * n * 4 * reps) as f64 / t0.elapsed().as_secs_f64() / 1e9
}

/// Full kernel grid; prints a table and appends results.
pub fn run_micro() -> Vec<MicroResult> {
    let results = micro(&MICRO_CTX, &MICRO_BATCH);
    let mc = memcpy_gbps();
    println!(
        "{:<7} {:>5} {:>5} {:>12} {:>8}",
        "kernel", "ctx", "batch", "µs/step", "GB/s"
    );
    for r in &results {
        println!(
            "{:<7} {:>5} {:>5} {:>12.1} {:>8.2}",
            r.kernel, r.ctx, r.batch, r.micros, r.gbps
        );
    }
    println!("memcpy bandwidth: {mc:.2} GB/s");
    for r in &results {
        append_result("micro", r);
    }
    append_result("memcpy", &serde_json::json!({ "gbps": mc }));
    results
}

#[derive(Debug, Clone, Default, Serialize)]
pub struct MacroResult {
    pub requests: usize,
    pub ok: usize,
    pub errors: usize,
    pub ttft_p50_ms: f64,
    pub ttft_p99_ms: f64,
    pub tpot_p50_ms: f64,
    pub tokens_per_s: f64,
    pub cache_hit_rate: f64,
    /// Share of engine time in schedule / gather / compute / sample (needs --nodes).
    pub step_breakdown_pct: Option<[f64; 4]>,
}

struct Sample {
    ttft: Duration,
    tpot: Option<Duration>,
    tokens: usize,
    prompt: u32,
    cached: u32,
}

fn percentile(xs: &mut [f64], p: f64) -> f64 {
    if xs.is_empty() {
        return 0.0;
    }
    xs.sort_by(f64::total_cmp);
    xs[((xs.len() - 1) as f64 * p).round() as usize]
}

/// Synthetic prompts: a `shared_prefix` share starts with one common prefix.
fn prompts(args: &Args) -> Vec<(Vec<u32>, bool)> {
    let mut rng = Lcg(42);
    let mut ids = |n: usize| -> Vec<u32> { (0..n).map(|_| (rng.next() % 49_000) as u32).collect() };
    let prefix = ids(MACRO_PREFIX);
    let mut picks = Lcg(9);
    (0..args.requests)
        .map(|_| {
            let shared = picks.unit() < args.shared_prefix;
            let slow = picks.unit() < args.slow_readers;
            let p = if shared {
                prefix.iter().copied().chain(ids(MACRO_SUFFIX)).collect()
            } else {
                ids(MACRO_PREFIX + MACRO_SUFFIX)
            };
            (p, slow)
        })
        .collect()
}

async fn one_request(
    mut client: GatewayClient<tonic::transport::Channel>,
    token_ids: Vec<u32>,
    slow: bool,
) -> anyhow::Result<Sample> {
    let t0 = Instant::now();
    let req = pb::GenerateRequest {
        request_id: String::new(),
        token_ids,
        max_tokens: MACRO_MAX_TOKENS,
        temperature: 0.0,
        seed: 0,
    };
    let mut s = client.generate(req).await?.into_inner();
    let (mut first, mut last, mut tokens) = (None, t0, 0usize);
    while let Some(ev) = s.message().await? {
        match ev.e {
            Some(pb::generate_event::E::TokenId(_)) => {
                last = Instant::now();
                first.get_or_insert(last);
                tokens += 1;
                if slow {
                    tokio::time::sleep(SLOW_READ_DELAY).await;
                }
            }
            Some(pb::generate_event::E::Finish(f)) => {
                let first = first.unwrap_or(last);
                return Ok(Sample {
                    ttft: first - t0,
                    tpot: (tokens > 1).then(|| (last - first) / (tokens as u32 - 1)),
                    tokens,
                    prompt: f.prompt_tokens,
                    cached: f.cached_tokens,
                });
            }
            None => {}
        }
    }
    anyhow::bail!("stream ended without Finish")
}

async fn node_stats(nodes: &[String]) -> Option<[u64; 4]> {
    if nodes.is_empty() {
        return None;
    }
    let mut sum = [0u64; 4];
    for addr in nodes {
        let mut c = NodeClient::connect(with_scheme(addr)).await.ok()?;
        let s = c.stats(Empty {}).await.ok()?.into_inner();
        for (acc, v) in sum
            .iter_mut()
            .zip([s.schedule_us, s.gather_us, s.compute_us, s.sample_us])
        {
            *acc += v;
        }
    }
    Some(sum)
}

/// Drive the cluster at `args.target` with `args.batch` requests in flight.
pub async fn run_macro(args: &Args) -> anyhow::Result<MacroResult> {
    let client = GatewayClient::connect(with_scheme(&args.target)).await?;
    let before = node_stats(&args.nodes).await;
    let gate = Arc::new(Semaphore::new(args.batch.max(1)));
    let t0 = Instant::now();
    let tasks: Vec<_> = prompts(args)
        .into_iter()
        .map(|(p, slow)| {
            let (client, gate) = (client.clone(), gate.clone());
            tokio::spawn(async move {
                let _permit = gate.acquire_owned().await;
                one_request(client, p, slow).await
            })
        })
        .collect();
    let mut samples = Vec::new();
    let mut errors = 0;
    for t in tasks {
        match t.await? {
            Ok(s) => samples.push(s),
            Err(e) => {
                errors += 1;
                eprintln!("request failed: {e:#}");
            }
        }
    }
    let wall = t0.elapsed().as_secs_f64();
    let after = node_stats(&args.nodes).await;
    let ms = |d: Duration| d.as_secs_f64() * 1e3;
    let mut ttft: Vec<f64> = samples.iter().map(|s| ms(s.ttft)).collect();
    let mut tpot: Vec<f64> = samples.iter().filter_map(|s| s.tpot.map(ms)).collect();
    let (prompt, cached) = samples.iter().fold((0u64, 0u64), |(p, c), s| {
        (p + s.prompt as u64, c + s.cached as u64)
    });
    let step_breakdown_pct = before.zip(after).map(|(b, a)| {
        let d: Vec<f64> = a
            .iter()
            .zip(b)
            .map(|(x, y)| x.saturating_sub(y) as f64)
            .collect();
        let total = d.iter().sum::<f64>().max(1.0);
        [0, 1, 2, 3].map(|i| 100.0 * d[i] / total)
    });
    let result = MacroResult {
        requests: args.requests,
        ok: samples.len(),
        errors,
        ttft_p50_ms: percentile(&mut ttft, 0.5),
        ttft_p99_ms: percentile(&mut ttft, 0.99),
        tpot_p50_ms: percentile(&mut tpot, 0.5),
        tokens_per_s: samples.iter().map(|s| s.tokens).sum::<usize>() as f64 / wall,
        cache_hit_rate: if prompt == 0 {
            0.0
        } else {
            cached as f64 / prompt as f64
        },
        step_breakdown_pct,
    };
    print_macro(&result);
    append_result("macro", &result);
    Ok(result)
}

fn print_macro(r: &MacroResult) {
    println!("requests      {} ok, {} errors", r.ok, r.errors);
    println!(
        "TTFT          p50 {:.1} ms, p99 {:.1} ms",
        r.ttft_p50_ms, r.ttft_p99_ms
    );
    println!("TPOT          p50 {:.2} ms", r.tpot_p50_ms);
    println!("throughput    {:.1} tokens/s", r.tokens_per_s);
    println!(
        "cache hits    {:.1}% of prompt tokens",
        100.0 * r.cache_hit_rate
    );
    if let Some([s, g, c, m]) = r.step_breakdown_pct {
        println!("engine time   schedule {s:.1}%  gather {g:.1}%  compute {c:.1}%  sample {m:.1}%");
    }
}

fn append_result(kind: &str, value: &impl Serialize) {
    let line = serde_json::json!({ "kind": kind, "result": value });
    let written = std::fs::OpenOptions::new()
        .create(true)
        .append(true)
        .open(RESULTS_FILE)
        .and_then(|mut f| writeln!(f, "{line}"));
    if let Err(e) = written {
        eprintln!("could not append to {RESULTS_FILE}: {e}");
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn micro_runs_small() {
        let r = micro(&[128], &[1]);
        let kernels: Vec<&str> = r.iter().map(|m| m.kernel.as_str()).collect();
        assert_eq!(kernels, vec!["gather", "paged"]);
        assert!(r.iter().all(|m| m.micros > 0.0 && m.gbps > 0.0));
    }

    #[test]
    fn percentile_picks_nearest_rank() {
        let mut xs = vec![5.0, 1.0, 3.0, 2.0, 4.0];
        assert_eq!(percentile(&mut xs, 0.5), 3.0);
        assert_eq!(percentile(&mut xs, 0.99), 5.0);
        assert_eq!(percentile(&mut [], 0.5), 0.0);
    }
}
