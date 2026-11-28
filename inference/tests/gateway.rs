//! Gateway routing end to end: fake decode nodes, a fake prefill node, real sockets.

use std::net::SocketAddr;
use std::time::Duration;

use clap::Parser;
use inference::cli::Args;
use inference::gateway::spawn_gateway;
use inference::node::spawn_node;
use inference::pb::{
    self, Empty, GenerateRequest, NodeGenerateRequest, gateway_client::GatewayClient,
    generate_event::E, node_client::NodeClient,
};
use tonic::Code;
use tonic::transport::Channel;

fn args(extra: &[&str]) -> Args {
    let mut v = vec!["inference", "--fake-model", "--listen", "127.0.0.1:0"];
    v.extend_from_slice(extra);
    Args::try_parse_from(v).unwrap()
}

async fn node() -> SocketAddr {
    spawn_node(&args(&["--role", "decode"])).await.unwrap().0
}

async fn gateway(nodes: &[SocketAddr], extra: &[&str]) -> GatewayClient<Channel> {
    let list = nodes
        .iter()
        .map(|a| a.to_string())
        .collect::<Vec<_>>()
        .join(",");
    let mut a = vec!["--role", "gateway", "--nodes", &list];
    a.extend_from_slice(extra);
    let (addr, _) = spawn_gateway(&args(&a)).await.unwrap();
    GatewayClient::connect(format!("http://{addr}"))
        .await
        .unwrap()
}

fn req(tokens: Vec<u32>, max_tokens: u32) -> GenerateRequest {
    GenerateRequest {
        request_id: "g".into(),
        token_ids: tokens,
        max_tokens,
        temperature: 0.0,
        seed: 0,
    }
}

/// Retries while the gateway has not yet heard from any node.
async fn open(
    gw: &mut GatewayClient<Channel>,
    r: GenerateRequest,
) -> Result<tonic::Streaming<pb::GenerateEvent>, tonic::Status> {
    for _ in 0..200 {
        match gw.generate(r.clone()).await {
            Err(s) if s.code() == Code::Unavailable => {
                tokio::time::sleep(Duration::from_millis(10)).await
            }
            other => return other.map(|r| r.into_inner()),
        }
    }
    panic!("gateway never saw a live node");
}

async fn finish(mut s: tonic::Streaming<pb::GenerateEvent>) -> (Vec<u32>, pb::Finish) {
    let mut toks = Vec::new();
    while let Some(ev) = s.message().await.unwrap() {
        match ev.e.unwrap() {
            E::TokenId(t) => toks.push(t),
            E::Finish(f) => return (toks, f),
        }
    }
    panic!("stream ended without Finish");
}

async fn stats(addr: SocketAddr) -> pb::NodeStats {
    let mut c = NodeClient::connect(format!("http://{addr}")).await.unwrap();
    c.stats(Empty {}).await.unwrap().into_inner()
}

#[tokio::test]
async fn routes_shared_prefix_to_same_node() {
    let (n0, n1) = (node().await, node().await);
    // warm node 1 directly; ties would otherwise go to node 0
    let mut c1 = NodeClient::connect(format!("http://{n1}")).await.unwrap();
    let mut s = c1
        .generate(NodeGenerateRequest {
            req: Some(req((0..40).collect(), 2)),
            prefill_addr: None,
        })
        .await
        .unwrap()
        .into_inner();
    while s.message().await.unwrap().is_some() {}
    let mut gw = gateway(&[n0, n1], &[]).await;
    tokio::time::sleep(Duration::from_millis(200)).await; // snapshot reaches the index
    let (toks, fin) = finish(open(&mut gw, req((0..40).collect(), 2)).await.unwrap()).await;
    assert_eq!(toks, vec![40, 41]);
    assert_eq!(
        fin.cached_tokens, 32,
        "routed to the node holding the prefix"
    );
    assert_eq!(stats(n0).await.prompt_tokens, 0);
}

#[tokio::test]
async fn node_down_reroutes() {
    let dead = {
        let l = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        l.local_addr().unwrap()
    };
    let live = node().await;
    let mut gw = gateway(&[dead, live], &[]).await;
    for i in 0..3 {
        let (toks, _) = finish(open(&mut gw, req(vec![i * 100], 2)).await.unwrap()).await;
        assert_eq!(toks, vec![i * 100 + 1, i * 100 + 2]);
    }
    assert_eq!(stats(live).await.output_tokens, 6);
}

#[tokio::test]
async fn sheds_when_overloaded() {
    let n = node().await;
    let mut gw = gateway(&[n], &["--max-queue-tokens", "0"]).await;
    let _busy = open(&mut gw, req(vec![1, 2, 3], 1000)).await.unwrap(); // never read
    tokio::time::sleep(Duration::from_millis(200)).await;
    let err = gw.generate(req(vec![7], 2)).await.unwrap_err();
    assert_eq!(err.code(), Code::ResourceExhausted);
}

#[tokio::test]
async fn rejects_invalid_request() {
    let n = node().await;
    let mut gw = gateway(&[n], &[]).await;
    let err = gw.generate(req(vec![1], 0)).await.unwrap_err();
    assert_eq!(err.code(), Code::InvalidArgument);
}

#[tokio::test]
async fn long_uncached_prompt_uses_prefill() {
    let prefill = spawn_node(&args(&["--role", "prefill"])).await.unwrap().0;
    let n = node().await;
    let p = prefill.to_string();
    let mut gw = gateway(&[n], &["--prefill-addr", &p, "--prefill-threshold", "16"]).await;
    let (toks, _) = finish(open(&mut gw, req((0..40).collect(), 2)).await.unwrap()).await;
    assert_eq!(toks, vec![40, 41]);
    assert_eq!(stats(prefill).await.prompt_tokens, 39);
}
