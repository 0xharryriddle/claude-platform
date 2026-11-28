//! Node role (decode or prefill): the gRPC front of one engine thread.
//!
//! Handlers are thin: they translate protobuf ↔ engine messages and turn the
//! engine's bounded channels into gRPC streams. Dropping a stream drops the
//! channel receiver, which the engine sees as a cancellation.

use std::net::SocketAddr;
use std::pin::Pin;
use std::time::Duration;

use anyhow::Context;
use tokio::net::TcpListener;
use tokio::sync::mpsc;
use tokio::task::JoinHandle;
use tokio_stream::wrappers::{ReceiverStream, TcpListenerStream};
use tokio_stream::{Stream, StreamExt};
use tonic::{Request, Response, Status};

use crate::attention::make_attention;
use crate::cli::Args;
use crate::kv::{BlockHash, KvCache};
use crate::model::{FakeModel, LlamaModel, Model, ModelConfig};
use crate::pb::{self, generate_event::E, node_client::NodeClient, node_server::NodeServer};
use crate::scheduler::{
    EngineConfig, EngineHandle, EngineMsg, FinishReason, GenEvent, GenRequest, PrefillJob,
    spawn_engine,
};

/// Vocabulary of the fake model (same size as SmolLM2's).
pub const FAKE_VOCAB: u32 = 49_152;
/// How often the KV event stream flushes (also its heartbeat).
pub const KV_EVENT_INTERVAL: Duration = Duration::from_millis(50);
/// A remote prefill slower than this is abandoned for local prefill.
pub const PREFILL_TIMEOUT: Duration = Duration::from_secs(10);

type GrpcStream<T> = Pin<Box<dyn Stream<Item = Result<T, Status>> + Send>>;

/// Model + KV pool + engine thread from CLI flags.
pub fn build_engine(
    args: &Args,
) -> anyhow::Result<(EngineHandle, mpsc::UnboundedReceiver<PrefillJob>)> {
    let model: Box<dyn Model> = if args.fake_model {
        Box::new(FakeModel::new(FAKE_VOCAB, FAKE_VOCAB - 1))
    } else {
        let cfg = ModelConfig::load(&args.model_dir)?;
        let attn = make_attention(args.attn, cfg.num_attention_heads, cfg.num_key_value_heads);
        Box::new(LlamaModel::load(&args.model_dir, attn)?)
    };
    let kv = KvCache::new(
        args.kv_blocks,
        model.config().kv_layout(),
        !args.no_prefix_cache,
    );
    let cfg = EngineConfig {
        step_tokens: args.step_tokens,
        pause_timeout: Duration::from_secs(args.pause_timeout),
        ..Default::default()
    };
    let (jobs, jobs_rx) = mpsc::unbounded_channel();
    Ok((spawn_engine(model, kv, cfg, jobs), jobs_rx))
}

/// Bind `args.listen` (port 0 = ephemeral) and serve the node in a task.
pub async fn spawn_node(args: &Args) -> anyhow::Result<(SocketAddr, JoinHandle<()>)> {
    let (engine, jobs) = build_engine(args)?;
    let listener = TcpListener::bind(&args.listen)
        .await
        .with_context(|| format!("bind {}", args.listen))?;
    let addr = listener.local_addr()?;
    tokio::spawn(run_prefill_jobs(jobs, engine.tx.clone()));
    let svc = NodeServer::new(NodeService { engine });
    let task = tokio::spawn(async move {
        let served = tonic::transport::Server::builder()
            .add_service(svc)
            .serve_with_incoming(TcpListenerStream::new(listener))
            .await;
        if let Err(e) = served {
            eprintln!("node {addr}: server stopped: {e}");
        }
    });
    Ok((addr, task))
}

/// Remote prefill worker: one task per job, so a slow prefill node never
/// delays another sequence. Any failure (connect, RPC, bad bytes, timeout)
/// becomes `KvFailed` and the engine prefills locally; block counts and sizes
/// are validated by the engine.
pub async fn run_prefill_jobs(
    mut jobs: mpsc::UnboundedReceiver<PrefillJob>,
    engine: std::sync::mpsc::Sender<EngineMsg>,
) {
    while let Some(job) = jobs.recv().await {
        let engine = engine.clone();
        tokio::spawn(async move {
            let seq_id = job.seq_id;
            let msg = match tokio::time::timeout(PREFILL_TIMEOUT, fetch_blocks(job)).await {
                Ok(Ok(blocks)) => EngineMsg::KvReady { seq_id, blocks },
                Ok(Err(e)) => {
                    eprintln!("remote prefill for seq {seq_id} failed, prefilling locally: {e:#}");
                    EngineMsg::KvFailed { seq_id }
                }
                Err(_) => {
                    eprintln!("remote prefill for seq {seq_id} timed out, prefilling locally");
                    EngineMsg::KvFailed { seq_id }
                }
            };
            let _ = engine.send(msg);
        });
    }
}

async fn fetch_blocks(job: PrefillJob) -> anyhow::Result<Vec<(u32, Vec<f32>)>> {
    let mut client = NodeClient::connect(with_scheme(&job.addr))
        .await
        .with_context(|| format!("connect {}", job.addr))?;
    let mut stream = client
        .prefill(pb::PrefillRequest {
            request_id: job.seq_id.to_string(),
            token_ids: job.token_ids,
            missing_blocks: job.missing_blocks,
        })
        .await?
        .into_inner();
    let mut blocks = Vec::new();
    while let Some(b) = stream.message().await? {
        let data = f32_from_le_bytes(&b.data).context("KV block is not whole f32s")?;
        blocks.push((b.block_index, data));
    }
    Ok(blocks)
}

/// Accept `host:port` as well as a full URI.
pub fn with_scheme(addr: &str) -> String {
    if addr.contains("://") {
        addr.to_string()
    } else {
        format!("http://{addr}")
    }
}

pub fn hash_to_bytes(h: BlockHash) -> Vec<u8> {
    h.to_le_bytes().to_vec()
}

pub fn hash_from_bytes(b: &[u8]) -> Option<BlockHash> {
    Some(BlockHash::from_le_bytes(b.try_into().ok()?))
}

pub fn f32_to_le_bytes(xs: &[f32]) -> Vec<u8> {
    xs.iter().flat_map(|x| x.to_le_bytes()).collect()
}

/// `None` when the byte length is not a multiple of 4.
pub fn f32_from_le_bytes(b: &[u8]) -> Option<Vec<f32>> {
    let (chunks, rest) = b.as_chunks::<4>();
    rest.is_empty()
        .then(|| chunks.iter().map(|c| f32::from_le_bytes(*c)).collect())
}

fn reason(r: FinishReason) -> pb::Reason {
    match r {
        FinishReason::Stop => pb::Reason::Stop,
        FinishReason::Length => pb::Reason::Length,
        FinishReason::Cancelled => pb::Reason::Cancelled,
        FinishReason::Error => pb::Reason::Error,
    }
}

fn to_pb(ev: GenEvent) -> pb::GenerateEvent {
    let e = match ev {
        GenEvent::Token(t) => E::TokenId(t),
        GenEvent::Finish(f) => E::Finish(pb::Finish {
            reason: reason(f.reason) as i32,
            prompt_tokens: f.prompt_tokens,
            cached_tokens: f.cached_tokens,
            output_tokens: f.output_tokens,
        }),
    };
    pb::GenerateEvent { e: Some(e) }
}

fn engine_gone<E>(_: E) -> Status {
    Status::unavailable("engine stopped")
}

struct NodeService {
    engine: EngineHandle,
}

impl NodeService {
    fn kv_batch(
        &self,
        stored: Vec<BlockHash>,
        removed: Vec<BlockHash>,
        snapshot: bool,
    ) -> pb::KvEventBatch {
        pb::KvEventBatch {
            stored: stored.into_iter().map(hash_to_bytes).collect(),
            removed: removed.into_iter().map(hash_to_bytes).collect(),
            queue_tokens: self.engine.queue_tokens(),
            free_blocks: self.engine.free_blocks(),
            snapshot,
        }
    }
}

#[tonic::async_trait]
impl pb::node_server::Node for NodeService {
    type GenerateStream = GrpcStream<pb::GenerateEvent>;
    type PrefillStream = GrpcStream<pb::KvBlock>;
    type KvEventsStream = GrpcStream<pb::KvEventBatch>;

    async fn generate(
        &self,
        request: Request<pb::NodeGenerateRequest>,
    ) -> Result<Response<Self::GenerateStream>, Status> {
        let msg = request.into_inner();
        let req = msg
            .req
            .ok_or_else(|| Status::invalid_argument("missing req"))?;
        let rx = self
            .engine
            .generate(GenRequest {
                request_id: req.request_id,
                token_ids: req.token_ids,
                max_tokens: req.max_tokens,
                temperature: req.temperature,
                seed: req.seed,
                prefill_addr: msg.prefill_addr,
            })
            .map_err(engine_gone)?;
        let stream = ReceiverStream::new(rx).map(|ev| Ok(to_pb(ev)));
        Ok(Response::new(Box::pin(stream)))
    }

    async fn prefill(
        &self,
        request: Request<pb::PrefillRequest>,
    ) -> Result<Response<Self::PrefillStream>, Status> {
        let req = request.into_inner();
        let (out, rx) = mpsc::channel(req.missing_blocks.len().max(1));
        self.engine
            .tx
            .send(EngineMsg::Prefill {
                token_ids: req.token_ids,
                missing_blocks: req.missing_blocks,
                out,
            })
            .map_err(engine_gone)?;
        let stream = ReceiverStream::new(rx).map(|item| match item {
            Ok((idx, data)) => Ok(pb::KvBlock {
                block_index: idx,
                data: f32_to_le_bytes(&data),
            }),
            Err(e) => Err(Status::invalid_argument(e.to_string())),
        });
        Ok(Response::new(Box::pin(stream)))
    }

    async fn kv_events(
        &self,
        _: Request<pb::Empty>,
    ) -> Result<Response<Self::KvEventsStream>, Status> {
        let (tx, rx) = mpsc::channel(16);
        let svc = NodeService {
            engine: self.engine.clone(),
        };
        tokio::spawn(async move {
            // events before the snapshot are already reflected in it
            svc.engine.drain_kv_events();
            let first = svc.kv_batch(svc.engine.snapshot(), Vec::new(), true);
            if tx.send(Ok(first)).await.is_err() {
                return;
            }
            let mut tick = tokio::time::interval(KV_EVENT_INTERVAL);
            loop {
                tick.tick().await;
                let ev = svc.engine.drain_kv_events();
                if tx
                    .send(Ok(svc.kv_batch(ev.stored, ev.removed, false)))
                    .await
                    .is_err()
                {
                    return; // subscriber gone
                }
            }
        });
        Ok(Response::new(Box::pin(ReceiverStream::new(rx))))
    }

    async fn stats(&self, _: Request<pb::Empty>) -> Result<Response<pb::NodeStats>, Status> {
        let s = self.engine.stats().await.map_err(engine_gone)?;
        Ok(Response::new(pb::NodeStats {
            steps: s.steps,
            schedule_us: s.schedule_us,
            gather_us: s.gather_us,
            compute_us: s.compute_us,
            sample_us: s.sample_us,
            prompt_tokens: s.prompt_tokens,
            cached_tokens: s.cached_tokens,
            output_tokens: s.output_tokens,
            running: s.running,
            paused: s.paused,
            waiting: s.waiting,
        }))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn wire_encodings_round_trip() {
        let h: BlockHash = 0x0123_4567_89ab_cdef_0011_2233_4455_6677;
        assert_eq!(hash_from_bytes(&hash_to_bytes(h)), Some(h));
        assert_eq!(hash_from_bytes(&[1, 2, 3]), None);
        let xs = vec![1.5f32, -2.0, 0.0];
        assert_eq!(f32_from_le_bytes(&f32_to_le_bytes(&xs)), Some(xs));
        assert_eq!(f32_from_le_bytes(&[0, 0, 0]), None);
    }
}
