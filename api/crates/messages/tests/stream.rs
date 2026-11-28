//! Streaming over a real HTTP socket: SSE format, pings, cancellation,
//! safety hold-back, and the local auth / rate-limit tiers.

use std::sync::Arc;
use std::sync::atomic::Ordering;
use std::time::Duration;

use futures::StreamExt;
use messages::app::{AppConfig, AppState, router};
use messages::fakes::*;
use serde_json::{Value, json};

const KEY: &str = "sk-plat-test";

struct World {
    auth: Arc<FakeAuth>,
    rl: Arc<FakeRateLimit>,
    safety: Arc<FakeSafety>,
    inference: Arc<FakeInference>,
    usage: Arc<MemoryUsage>,
    url: String,
}

async fn world_with(inference: FakeInference, cfg: AppConfig) -> World {
    let auth = Arc::new(FakeAuth::with_key(KEY, "acme"));
    let rl = Arc::new(FakeRateLimit::default());
    let safety = Arc::new(FakeSafety::blocking(&["forbidden-demo-word"]));
    let inference = Arc::new(inference);
    let usage = Arc::new(MemoryUsage::default());
    let app = router(Arc::new(AppState {
        tokenizer: test_tokenizer(),
        auth: auth.clone(),
        ratelimit: rl.clone(),
        safety: safety.clone(),
        inference: inference.clone(),
        usage: usage.clone(),
        local: Default::default(),
        cfg,
    }));
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let url = format!("http://{}/v1/messages", listener.local_addr().unwrap());
    tokio::spawn(async move { axum::serve(listener, app).await.unwrap() });
    World {
        auth,
        rl,
        safety,
        inference,
        usage,
        url,
    }
}

async fn world(inference: FakeInference) -> World {
    world_with(inference, AppConfig::default()).await
}

fn body(text: &str, stream: bool) -> Value {
    json!({"model": "smollm2-135m-instruct", "max_tokens": 64, "stream": stream,
           "messages": [{"role": "user", "content": text}]})
}

async fn send(w: &World, b: Value, key: &str) -> reqwest::Response {
    reqwest::Client::new()
        .post(&w.url)
        .header("x-api-key", key)
        .json(&b)
        .send()
        .await
        .unwrap()
}

/// (event name, data) pairs of a complete SSE body.
fn parse_sse(text: &str) -> Vec<(String, Value)> {
    text.split("\n\n")
        .filter(|f| !f.trim().is_empty())
        .map(|frame| {
            let mut name = String::new();
            let mut data = String::new();
            for line in frame.lines() {
                if let Some(v) = line.strip_prefix("event: ") {
                    name = v.to_string();
                } else if let Some(v) = line.strip_prefix("data: ") {
                    data.push_str(v);
                }
            }
            (name, serde_json::from_str(&data).unwrap())
        })
        .collect()
}

async fn events(w: &World, b: Value) -> Vec<(String, Value)> {
    let resp = send(w, b, KEY).await;
    assert_eq!(resp.status(), 200);
    assert!(
        resp.headers()["content-type"]
            .to_str()
            .unwrap()
            .starts_with("text/event-stream")
    );
    parse_sse(&resp.text().await.unwrap())
}

async fn eventually(what: &str, f: impl Fn() -> bool) {
    for _ in 0..200 {
        if f() {
            return;
        }
        tokio::time::sleep(Duration::from_millis(10)).await;
    }
    panic!("timed out waiting for: {what}");
}

#[tokio::test]
async fn sse_event_order() {
    let w = world(FakeInference::text("Paris.")).await;
    let ev = events(&w, body("Capital of France?", true)).await;
    let names: Vec<&str> = ev
        .iter()
        .map(|(n, _)| n.as_str())
        .filter(|n| *n != "ping")
        .collect();
    assert_eq!(names.first(), Some(&"message_start"));
    assert_eq!(names[1], "content_block_start");
    assert!(
        names[2..names.len() - 3]
            .iter()
            .all(|n| *n == "content_block_delta")
    );
    assert_eq!(
        &names[names.len() - 3..],
        ["content_block_stop", "message_delta", "message_stop"]
    );
    let start = &ev[0].1;
    assert_eq!(start["type"], "message_start");
    assert_eq!(start["message"]["role"], "assistant");
    assert!(start["message"]["usage"]["input_tokens"].as_u64().unwrap() > 0);
    let text: String = ev
        .iter()
        .filter(|(n, _)| n == "content_block_delta")
        .map(|(_, d)| d["delta"]["text"].as_str().unwrap().to_string())
        .collect();
    assert_eq!(text, "Paris.");
    let delta = &ev.iter().find(|(n, _)| n == "message_delta").unwrap().1;
    assert_eq!(delta["delta"]["stop_reason"], "end_turn");
    assert!(delta["usage"]["output_tokens"].as_u64().unwrap() > 0);
}

#[tokio::test]
async fn sse_tool_use_events() {
    let w = world(FakeInference::text(
        "<tool_call>{\"name\": \"get_weather\", \"arguments\": {\"city\": \"Paris\"}}</tool_call>",
    ))
    .await;
    let mut b = body("Weather?", true);
    b["tools"] = json!([{"name": "get_weather", "input_schema": {"type": "object"}}]);
    let ev = events(&w, b).await;
    let start = ev
        .iter()
        .find(|(n, d)| n == "content_block_start" && d["content_block"]["type"] == "tool_use")
        .unwrap();
    assert_eq!(start.1["content_block"]["name"], "get_weather");
    assert_eq!(start.1["content_block"]["input"], json!({}));
    let args: String = ev
        .iter()
        .filter(|(_, d)| d["delta"]["type"] == "input_json_delta")
        .map(|(_, d)| d["delta"]["partial_json"].as_str().unwrap().to_string())
        .collect();
    assert_eq!(
        serde_json::from_str::<Value>(&args).unwrap(),
        json!({"city": "Paris"})
    );
    let delta = &ev.iter().find(|(n, _)| n == "message_delta").unwrap().1;
    assert_eq!(delta["delta"]["stop_reason"], "tool_use");
}

#[tokio::test]
async fn ping_when_idle() {
    let cfg = AppConfig {
        ping_interval: Duration::from_millis(100),
        ..Default::default()
    };
    let w = world_with(
        FakeInference::text("Hi").with_delay(Duration::from_millis(300)),
        cfg,
    )
    .await;
    let ev = events(&w, body("hi", true)).await;
    assert!(ev.iter().any(|(n, d)| n == "ping" && d["type"] == "ping"));
}

#[tokio::test]
async fn client_disconnect_cancels_upstream() {
    let long = "word ".repeat(200);
    let w = world(FakeInference::text(&long).with_delay(Duration::from_millis(20))).await;
    let resp = send(&w, body("go", true), KEY).await;
    let mut chunks = resp.bytes_stream();
    let mut seen = String::new();
    while !seen.contains("content_block_delta") {
        seen.push_str(std::str::from_utf8(&chunks.next().await.unwrap().unwrap()).unwrap());
    }
    drop(chunks);
    eventually("upstream cancelled", || w.inference.cancelled()).await;
    eventually("usage recorded", || w.usage.records().len() == 1).await;
    let rec = &w.usage.records()[0];
    assert!(rec.output_tokens > 0 && (rec.output_tokens as usize) < w.inference.script_len());
    eventually("refund", || !w.rl.refunds().is_empty()).await;
    assert_eq!(w.rl.refunds()[0].output_tokens, 64 - rec.output_tokens);
}

#[tokio::test]
async fn disconnect_before_first_token_refunds() {
    let w = world(FakeInference::text("late answer").with_delay(Duration::from_millis(500))).await;
    let resp = send(&w, body("go", true), KEY).await;
    let mut chunks = resp.bytes_stream();
    let first = chunks.next().await.unwrap().unwrap();
    assert!(
        std::str::from_utf8(&first)
            .unwrap()
            .contains("message_start")
    );
    drop(chunks);
    eventually("usage recorded", || w.usage.records().len() == 1).await;
    assert_eq!(w.usage.records()[0].output_tokens, 0);
    eventually("refund", || !w.rl.refunds().is_empty()).await;
    assert_eq!(w.rl.refunds()[0].output_tokens, 64);
}

#[tokio::test]
async fn safety_blocks_mid_stream() {
    let w = world(FakeInference::text(
        "This is fine text, then forbidden-demo-word appears, then more text follows.",
    ))
    .await;
    let ev = events(&w, body("hi", true)).await;
    let last = ev.iter().rev().find(|(n, _)| n != "ping").unwrap();
    assert_eq!(last.0, "error");
    assert_eq!(last.1["error"]["type"], "safety_error");
    assert!(!ev.iter().any(|(n, _)| n == "message_stop"));
    let sent: String = ev
        .iter()
        .filter_map(|(_, d)| d["delta"]["text"].as_str())
        .collect();
    assert!(
        sent.starts_with("This is"),
        "text before the window was sent: {sent:?}"
    );
    assert!(
        !sent.contains("forbidden"),
        "the blocked text never reaches the client: {sent:?}"
    );
}

#[tokio::test]
async fn safety_down_fails_open_on_output() {
    let w = world(FakeInference::text("All good.")).await;
    w.safety.output_down.store(true, Ordering::SeqCst);
    let ev = events(&w, body("hi", true)).await;
    assert!(ev.iter().any(|(n, _)| n == "message_stop"));
}

#[tokio::test]
async fn auth_cache_avoids_second_call() {
    let w = world(FakeInference::text("ok")).await;
    assert_eq!(send(&w, body("a", false), KEY).await.status(), 200);
    assert_eq!(send(&w, body("b", false), KEY).await.status(), 200);
    assert_eq!(w.auth.calls.load(Ordering::SeqCst), 1);
}

#[tokio::test]
async fn negative_cache_for_bad_key() {
    let w = world(FakeInference::text("ok")).await;
    assert_eq!(
        send(&w, body("a", false), "sk-plat-bad").await.status(),
        401
    );
    assert_eq!(
        send(&w, body("b", false), "sk-plat-bad").await.status(),
        401
    );
    assert_eq!(w.auth.calls.load(Ordering::SeqCst), 1);
}

#[tokio::test]
async fn auth_down_serves_cached_keys() {
    let w = world(FakeInference::text("ok")).await;
    assert_eq!(send(&w, body("a", false), KEY).await.status(), 200);
    w.auth.down.store(true, Ordering::SeqCst);
    assert_eq!(send(&w, body("b", false), KEY).await.status(), 200);
    assert_eq!(
        send(&w, body("c", false), "sk-plat-new").await.status(),
        503
    );
}

#[tokio::test]
async fn deny_cache_skips_ratelimit() {
    let w = world(FakeInference::text("ok")).await;
    w.rl.deny_for_ms(5000);
    assert_eq!(send(&w, body("a", false), KEY).await.status(), 429);
    let second = send(&w, body("b", false), KEY).await;
    assert_eq!(second.status(), 429);
    assert!(second.headers().get("retry-after").is_some());
    assert_eq!(w.rl.reserves().len(), 1, "second request answered locally");
}

#[tokio::test]
async fn lease_skips_reserve() {
    let w = world(FakeInference::text("ok")).await;
    assert_eq!(send(&w, body("a", false), KEY).await.status(), 200);
    eventually("lease fetched", || w.rl.leases().len() == 1).await;
    assert_eq!(send(&w, body("b", false), KEY).await.status(), 200);
    assert_eq!(
        w.rl.reserves().len(),
        1,
        "second request spent the local lease"
    );
    // 5% of the test limits
    assert_eq!(w.rl.leases()[0].requests, 3);
    assert_eq!(w.rl.leases()[0].output_tokens, 1000);
}

#[tokio::test]
async fn ratelimit_timeout_fails_open() {
    let w = world(FakeInference::text("ok")).await;
    *w.rl.delay.lock().unwrap() = Duration::from_millis(200);
    let t0 = std::time::Instant::now();
    assert_eq!(send(&w, body("a", false), KEY).await.status(), 200);
    assert!(
        t0.elapsed() < Duration::from_millis(200),
        "did not wait for the slow limiter"
    );
}

#[tokio::test]
async fn request_larger_than_org_limit_is_400_and_does_not_lock_the_org() {
    // An org allowed 100 output tokens per minute asks for 200 in one request:
    // it can never succeed, and it must not lock the org's other requests out.
    let mut w = world(FakeInference::text("ok")).await;
    let small = proto::platform::Limits {
        rpm: 60,
        input_tpm: 100_000,
        output_tpm: 100,
    };
    w.auth = Arc::new(FakeAuth::with_key_limits(KEY, "acme", small));
    let w = rebuild(w).await;
    let mut big = body("hi", false);
    big["max_tokens"] = json!(200);
    let resp = send(&w, big, KEY).await;
    assert_eq!(resp.status(), 400);
    assert!(
        w.rl.reserves().is_empty(),
        "no reservation for a request that can never fit"
    );
    let mut ok = body("hi", false);
    ok["max_tokens"] = json!(50);
    assert_eq!(
        send(&w, ok, KEY).await.status(),
        200,
        "the org is not locked out"
    );
}

/// Re-serves the router with the (possibly replaced) dependencies of `w`.
async fn rebuild(w: World) -> World {
    let app = router(Arc::new(AppState {
        tokenizer: test_tokenizer(),
        auth: w.auth.clone(),
        ratelimit: w.rl.clone(),
        safety: w.safety.clone(),
        inference: w.inference.clone(),
        usage: w.usage.clone(),
        local: Default::default(),
        cfg: AppConfig::default(),
    }));
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let url = format!("http://{}/v1/messages", listener.local_addr().unwrap());
    tokio::spawn(async move { axum::serve(listener, app).await.unwrap() });
    World { url, ..w }
}
