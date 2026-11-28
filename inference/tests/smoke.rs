//! Real-model smoke test of the whole cluster (prefill + decode + gateway).
//! Needs the weights: `./scripts/fetch-model.sh`, then
//! `MODEL_DIR=models/smollm2-135m cargo test --release --test smoke -- --ignored`.

use clap::Parser;
use inference::cli::Args;
use inference::gateway::spawn_gateway;
use inference::node::spawn_node;
use inference::pb::{GenerateRequest, gateway_client::GatewayClient, generate_event::E};

fn args(dir: &str, extra: &[&str]) -> Args {
    let mut v = vec![
        "inference",
        "--model-dir",
        dir,
        "--listen",
        "127.0.0.1:0",
        "--kv-blocks",
        "64",
    ];
    v.extend_from_slice(extra);
    Args::try_parse_from(v).unwrap()
}

#[tokio::test]
#[ignore = "needs model weights (MODEL_DIR)"]
async fn real_model_cluster_is_deterministic_and_caches() {
    let dir = std::env::var("MODEL_DIR").expect("set MODEL_DIR to the SmolLM2-135M directory");
    let prefill = spawn_node(&args(&dir, &["--role", "prefill"]))
        .await
        .unwrap()
        .0;
    let decode = spawn_node(&args(&dir, &["--role", "decode", "--attn", "paged"]))
        .await
        .unwrap()
        .0;
    let (p, d) = (prefill.to_string(), decode.to_string());
    let gw_args = args(
        &dir,
        &[
            "--role",
            "gateway",
            "--nodes",
            &d,
            "--prefill-addr",
            &p,
            "--prefill-threshold",
            "8",
        ],
    );
    let (gw, _) = spawn_gateway(&gw_args).await.unwrap();
    let mut client = GatewayClient::connect(format!("http://{gw}"))
        .await
        .unwrap();
    tokio::time::sleep(std::time::Duration::from_millis(300)).await; // node subscription

    let req = GenerateRequest {
        request_id: "smoke".into(),
        token_ids: (1..=20).map(|i| i * 101).collect(),
        max_tokens: 16,
        temperature: 0.0,
        seed: 0,
    };
    let mut runs = Vec::new();
    for _ in 0..2 {
        let mut s = client.generate(req.clone()).await.unwrap().into_inner();
        let (mut toks, mut cached) = (Vec::new(), 0);
        while let Some(ev) = s.message().await.unwrap() {
            match ev.e.unwrap() {
                E::TokenId(t) => toks.push(t),
                E::Finish(f) => cached = f.cached_tokens,
            }
        }
        runs.push((toks, cached));
    }
    assert!(!runs[0].0.is_empty(), "model produced no tokens");
    assert_eq!(
        runs[0].0, runs[1].0,
        "greedy decoding must be deterministic"
    );
    assert!(runs[1].1 > 0, "second run should reuse the cached prefix");
}
