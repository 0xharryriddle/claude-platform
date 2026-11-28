//! Overhead of the Messages API Layer itself: time from "request handed to
//! the router" to "Inference Layer called", with zero-latency fakes for
//! every dependency. Run:
//!   cargo run --release -p messages --features fakes --bin overhead

use std::io::Write;
use std::sync::{Arc, Mutex};
use std::time::Instant;

use axum::body::Body;
use axum::http::Request;
use futures::StreamExt;
use messages::app::{AppConfig, AppState, router};
use messages::deps::{
    DepError, FinishKind, InferEvent, InferRequest, InferStream, InferenceClient,
};
use messages::fakes::*;
use tower::ServiceExt;

const REQUESTS: usize = 2_000;
const KEY: &str = "sk-plat-bench";

/// Records when it was called and answers with an immediate finish.
#[derive(Default)]
struct Stopwatch {
    called_at: Mutex<Option<Instant>>,
}

#[tonic::async_trait]
impl InferenceClient for Stopwatch {
    async fn generate(&self, req: InferRequest) -> Result<InferStream, DepError> {
        *self.called_at.lock().unwrap() = Some(Instant::now());
        let finish = InferEvent::Finish {
            reason: FinishKind::Stop,
            prompt_tokens: req.token_ids.len() as u32,
            cached_tokens: 0,
            output_tokens: 0,
        };
        Ok(futures::stream::iter([Ok(finish)]).boxed())
    }
}

fn percentile(sorted: &[f64], p: f64) -> f64 {
    sorted[((sorted.len() - 1) as f64 * p).round() as usize]
}

#[tokio::main]
async fn main() {
    let rl = Arc::new(FakeRateLimit::default());
    let inference = Arc::new(Stopwatch::default());
    let app = router(Arc::new(AppState {
        tokenizer: test_tokenizer(),
        auth: Arc::new(FakeAuth::with_key(KEY, "bench")),
        ratelimit: rl,
        safety: Arc::new(FakeSafety::blocking(&[])),
        inference: inference.clone(),
        usage: Arc::new(MemoryUsage::default()),
        local: Default::default(),
        cfg: AppConfig::default(),
    }));
    let body = serde_json::json!({
        "model": "smollm2-135m-instruct", "max_tokens": 1,
        "system": "You are a concise assistant.",
        "messages": [{"role": "user", "content": "What is the capital of France? Answer in one word, please."}]
    })
    .to_string();
    let mut micros = Vec::with_capacity(REQUESTS);
    for _ in 0..REQUESTS {
        let req = Request::post("/v1/messages")
            .header("content-type", "application/json")
            .header("x-api-key", KEY)
            .body(Body::from(body.clone()))
            .unwrap();
        let t0 = Instant::now();
        let resp = app.clone().oneshot(req).await.unwrap();
        assert!(resp.status().is_success(), "status {}", resp.status());
        let called = inference
            .called_at
            .lock()
            .unwrap()
            .take()
            .expect("inference called");
        micros.push(called.duration_since(t0).as_secs_f64() * 1e6);
    }
    micros.sort_by(f64::total_cmp);
    let (p50, p99) = (percentile(&micros, 0.5), percentile(&micros, 0.99));
    println!("requests: {REQUESTS}");
    println!("overhead (request received → inference called): p50 {p50:.1} µs, p99 {p99:.1} µs");
    let line = serde_json::json!({"kind": "api_overhead", "requests": REQUESTS, "p50_us": p50, "p99_us": p99});
    if let Ok(mut f) = std::fs::OpenOptions::new()
        .create(true)
        .append(true)
        .open("bench-results.jsonl")
    {
        let _ = writeln!(f, "{line}");
    }
}
