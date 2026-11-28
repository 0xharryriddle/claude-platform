//! Disaggregated prefill: a decode node asks a prefill node for KV blocks and
//! falls back to local prefill on any failure. Fake models, real sockets.

use std::net::SocketAddr;
use std::time::Duration;

use clap::Parser;
use inference::cli::Args;
use inference::node::spawn_node;
use inference::pb::{
    self, Empty, GenerateRequest, NodeGenerateRequest,
    generate_event::E,
    node_client::NodeClient,
    node_server::{Node, NodeServer},
};
use tokio_stream::wrappers::TcpListenerStream;
use tonic::transport::Channel;
use tonic::{Request, Response, Status};

async fn start_node(kv_blocks: usize) -> SocketAddr {
    let args = Args::try_parse_from([
        "inference",
        "--role",
        "decode",
        "--fake-model",
        "--listen",
        "127.0.0.1:0",
        "--kv-blocks",
        &kv_blocks.to_string(),
    ])
    .unwrap();
    spawn_node(&args).await.unwrap().0
}

async fn client(addr: SocketAddr) -> NodeClient<Channel> {
    NodeClient::connect(format!("http://{addr}")).await.unwrap()
}

fn req(prefill: Option<String>) -> NodeGenerateRequest {
    NodeGenerateRequest {
        req: Some(GenerateRequest {
            request_id: "r".into(),
            token_ids: (0..40).collect(),
            max_tokens: 4,
            temperature: 0.0,
            seed: 0,
        }),
        prefill_addr: prefill,
    }
}

async fn tokens(c: &mut NodeClient<Channel>, prefill: Option<String>) -> Vec<u32> {
    let mut s = c.generate(req(prefill)).await.unwrap().into_inner();
    let mut out = Vec::new();
    let read = async {
        while let Some(ev) = s.message().await.unwrap() {
            match ev.e.unwrap() {
                E::TokenId(t) => out.push(t),
                E::Finish(f) => {
                    assert_eq!(f.reason(), pb::Reason::Length);
                    return;
                }
            }
        }
        panic!("stream ended without Finish");
    };
    tokio::time::timeout(Duration::from_secs(15), read)
        .await
        .expect("generation timed out");
    out
}

const LOCAL: [u32; 4] = [40, 41, 42, 43];

#[tokio::test]
async fn remote_prefill_used() {
    let prefill = start_node(64).await;
    let mut decode = client(start_node(64).await).await;
    let out = tokens(&mut decode, Some(format!("http://{prefill}"))).await;
    assert_eq!(out, LOCAL);
    let st = client(prefill)
        .await
        .stats(Empty {})
        .await
        .unwrap()
        .into_inner();
    assert_eq!(
        st.prompt_tokens, 39,
        "prefill node computed the prompt minus its last token"
    );
}

#[tokio::test]
async fn prefill_unreachable_fallback() {
    let closed = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let addr = closed.local_addr().unwrap();
    drop(closed);
    let mut decode = client(start_node(64).await).await;
    assert_eq!(
        tokens(&mut decode, Some(format!("http://{addr}"))).await,
        LOCAL
    );
}

/// Prefill server that misbehaves on purpose.
#[derive(Clone, Copy)]
enum Stub {
    /// Returns one block whose byte length is wrong.
    BadBlock,
    /// Never answers.
    Hang,
}

type Boxed<T> = std::pin::Pin<Box<dyn tokio_stream::Stream<Item = Result<T, Status>> + Send>>;

#[tonic::async_trait]
impl Node for Stub {
    type GenerateStream = Boxed<pb::GenerateEvent>;
    type PrefillStream = Boxed<pb::KvBlock>;
    type KvEventsStream = Boxed<pb::KvEventBatch>;

    async fn generate(
        &self,
        _: Request<NodeGenerateRequest>,
    ) -> Result<Response<Self::GenerateStream>, Status> {
        Err(Status::unimplemented("stub"))
    }

    async fn prefill(
        &self,
        _: Request<pb::PrefillRequest>,
    ) -> Result<Response<Self::PrefillStream>, Status> {
        match self {
            Stub::BadBlock => {
                let block = pb::KvBlock {
                    block_index: 0,
                    data: vec![0; 12],
                };
                Ok(Response::new(Box::pin(tokio_stream::iter([Ok(block)]))))
            }
            Stub::Hang => Ok(Response::new(Box::pin(tokio_stream::pending()))),
        }
    }

    async fn kv_events(&self, _: Request<Empty>) -> Result<Response<Self::KvEventsStream>, Status> {
        Err(Status::unimplemented("stub"))
    }

    async fn stats(&self, _: Request<Empty>) -> Result<Response<pb::NodeStats>, Status> {
        Err(Status::unimplemented("stub"))
    }
}

async fn start_stub(stub: Stub) -> SocketAddr {
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    tokio::spawn(
        tonic::transport::Server::builder()
            .add_service(NodeServer::new(stub))
            .serve_with_incoming(TcpListenerStream::new(listener)),
    );
    addr
}

#[tokio::test]
async fn bad_prefill_blocks_fallback() {
    let stub = start_stub(Stub::BadBlock).await;
    let mut decode = client(start_node(64).await).await;
    assert_eq!(
        tokens(&mut decode, Some(format!("http://{stub}"))).await,
        LOCAL
    );
}

#[tokio::test]
async fn cancel_during_kv_transfer() {
    let stub = start_stub(Stub::Hang).await;
    let decode_addr = start_node(8).await;
    let mut decode = client(decode_addr).await;
    let s = decode
        .generate(req(Some(format!("http://{stub}"))))
        .await
        .unwrap()
        .into_inner();
    // wait until the seq holds its blocks while awaiting KV, then hang up
    let mut events = decode.kv_events(Empty {}).await.unwrap().into_inner();
    loop {
        if events.message().await.unwrap().unwrap().free_blocks < 8 {
            break;
        }
    }
    drop(s);
    tokio::time::timeout(Duration::from_secs(5), async {
        loop {
            let b = events.message().await.unwrap().unwrap();
            let st = decode.stats(Empty {}).await.unwrap().into_inner();
            if b.free_blocks == 8 && st.running + st.paused + st.waiting == 0 {
                return;
            }
        }
    })
    .await
    .expect("awaiting seq not released after client drop");
}
