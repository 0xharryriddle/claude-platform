//! Node gRPC service end to end, over a real socket, with the fake model.

use std::time::Duration;

use clap::Parser;
use inference::cli::Args;
use inference::node::spawn_node;
use inference::pb::{
    self, Empty, GenerateRequest, NodeGenerateRequest, generate_event::E, node_client::NodeClient,
};
use tonic::transport::Channel;

async fn node(kv_blocks: usize) -> NodeClient<Channel> {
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
    let (addr, _task) = spawn_node(&args).await.unwrap();
    NodeClient::connect(format!("http://{addr}")).await.unwrap()
}

fn gen_req(tokens: Vec<u32>, max_tokens: u32) -> NodeGenerateRequest {
    NodeGenerateRequest {
        req: Some(GenerateRequest {
            request_id: "t".into(),
            token_ids: tokens,
            max_tokens,
            temperature: 0.0,
            seed: 0,
        }),
        prefill_addr: None,
    }
}

async fn run(c: &mut NodeClient<Channel>, tokens: Vec<u32>, max: u32) -> (Vec<u32>, pb::Finish) {
    let mut s = c.generate(gen_req(tokens, max)).await.unwrap().into_inner();
    let mut toks = Vec::new();
    while let Some(ev) = s.message().await.unwrap() {
        match ev.e.unwrap() {
            E::TokenId(t) => toks.push(t),
            E::Finish(f) => return (toks, f),
        }
    }
    panic!("stream ended without Finish");
}

#[tokio::test]
async fn node_generate_streams() {
    let mut c = node(64).await;
    let (toks, fin) = run(&mut c, vec![1, 2, 3], 5).await;
    assert_eq!(toks, vec![4, 5, 6, 7, 8]);
    assert_eq!(fin.reason(), pb::Reason::Length);
    assert_eq!((fin.prompt_tokens, fin.output_tokens), (3, 5));
}

#[tokio::test]
async fn node_rejects_missing_request() {
    let mut c = node(64).await;
    let err = c
        .generate(NodeGenerateRequest {
            req: None,
            prefill_addr: None,
        })
        .await
        .unwrap_err();
    assert_eq!(err.code(), tonic::Code::InvalidArgument);
}

#[tokio::test]
async fn node_kv_events_snapshot_then_stored() {
    let mut c = node(64).await;
    let mut events = c.kv_events(Empty {}).await.unwrap().into_inner();
    let first = events.message().await.unwrap().unwrap();
    assert!(first.snapshot && first.stored.is_empty());
    assert_eq!(first.free_blocks, 64);
    run(&mut c, (0..20).collect(), 2).await; // fills one full block
    let stored = tokio::time::timeout(Duration::from_secs(5), async {
        loop {
            let b = events.message().await.unwrap().unwrap();
            if !b.stored.is_empty() {
                return b.stored;
            }
        }
    })
    .await
    .expect("no stored event");
    assert!(stored.iter().all(|h| h.len() == 16));
}

#[tokio::test]
async fn node_client_drop_releases_blocks() {
    let mut c = node(8).await;
    let mut s = c
        .generate(gen_req((0..20).collect(), 100))
        .await
        .unwrap()
        .into_inner();
    assert!(matches!(
        s.message().await.unwrap().unwrap().e,
        Some(E::TokenId(_))
    ));
    drop(s);
    let mut events = c.kv_events(Empty {}).await.unwrap().into_inner();
    tokio::time::timeout(Duration::from_secs(5), async {
        loop {
            let b = events.message().await.unwrap().unwrap();
            let st = c.stats(Empty {}).await.unwrap().into_inner();
            if b.free_blocks == 8 && st.running + st.paused == 0 {
                return;
            }
        }
    })
    .await
    .expect("blocks not released after client drop");
}

#[tokio::test]
async fn node_stats_counts_tokens() {
    let mut c = node(64).await;
    run(&mut c, vec![1, 2, 3], 5).await;
    let st = c.stats(Empty {}).await.unwrap().into_inner();
    assert_eq!((st.prompt_tokens, st.output_tokens), (3, 5));
    assert!(st.steps >= 5);
}
