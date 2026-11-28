//! The HTTP API against fake dependencies (no network, no infrastructure).

use std::sync::Arc;
use std::sync::atomic::Ordering;

use axum::body::Body;
use axum::http::{Request, StatusCode};
use messages::app::{AppConfig, AppState, router};
use messages::deps::{DepError, FinishKind};
use messages::fakes::*;
use serde_json::{Value, json};
use tower::ServiceExt;

const KEY: &str = "sk-plat-test";

struct World {
    auth: Arc<FakeAuth>,
    rl: Arc<FakeRateLimit>,
    safety: Arc<FakeSafety>,
    inference: Arc<FakeInference>,
    usage: Arc<MemoryUsage>,
}

impl World {
    fn new(inference: FakeInference) -> Self {
        Self {
            auth: Arc::new(FakeAuth::with_key(KEY, "acme")),
            rl: Arc::new(FakeRateLimit::default()),
            safety: Arc::new(FakeSafety::blocking(&["forbidden-demo-word"])),
            inference: Arc::new(inference),
            usage: Arc::new(MemoryUsage::default()),
        }
    }

    fn app(&self) -> axum::Router {
        router(Arc::new(AppState {
            tokenizer: test_tokenizer(),
            auth: self.auth.clone(),
            ratelimit: self.rl.clone(),
            safety: self.safety.clone(),
            inference: self.inference.clone(),
            usage: self.usage.clone(),
            local: Default::default(),
            cfg: AppConfig::default(),
        }))
    }

    async fn post(
        &self,
        body: Value,
        key: Option<&str>,
    ) -> (StatusCode, axum::http::HeaderMap, Value) {
        let mut req = Request::post("/v1/messages").header("content-type", "application/json");
        if let Some(k) = key {
            req = req.header("x-api-key", k);
        }
        let resp = self
            .app()
            .oneshot(req.body(Body::from(body.to_string())).unwrap())
            .await
            .unwrap();
        let (status, headers) = (resp.status(), resp.headers().clone());
        let bytes = axum::body::to_bytes(resp.into_body(), usize::MAX)
            .await
            .unwrap();
        (
            status,
            headers,
            serde_json::from_slice(&bytes).unwrap_or(Value::Null),
        )
    }
}

fn ask(text: &str) -> Value {
    json!({"model": "smollm2-135m-instruct", "max_tokens": 64, "messages": [{"role": "user", "content": text}]})
}

#[tokio::test]
async fn non_stream_returns_message() {
    let w = World::new(FakeInference::text("Paris."));
    let (status, headers, body) = w.post(ask("Capital of France?"), Some(KEY)).await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert!(headers.get("request-id").is_some());
    assert_eq!(body["type"], "message");
    assert_eq!(body["role"], "assistant");
    assert_eq!(body["content"][0]["type"], "text");
    assert_eq!(body["content"][0]["text"], "Paris.");
    assert_eq!(body["stop_reason"], "end_turn");
    assert!(body["usage"]["input_tokens"].as_u64().unwrap() > 10);
    assert_eq!(body["usage"]["output_tokens"], w.inference.emitted() as u64);
}

#[tokio::test]
async fn missing_key_401() {
    let w = World::new(FakeInference::text("x"));
    let (status, _, body) = w.post(ask("hi"), None).await;
    assert_eq!(status, StatusCode::UNAUTHORIZED);
    assert_eq!(body["type"], "error");
    assert_eq!(body["error"]["type"], "authentication_error");
    let (status, _, _) = w.post(ask("hi"), Some("sk-plat-wrong")).await;
    assert_eq!(status, StatusCode::UNAUTHORIZED);
}

#[tokio::test]
async fn bad_json_400() {
    let w = World::new(FakeInference::text("x"));
    let (status, _, body) = w
        .post(json!({"model": "smollm2-135m-instruct"}), Some(KEY))
        .await;
    assert_eq!(status, StatusCode::BAD_REQUEST);
    assert_eq!(body["error"]["type"], "invalid_request_error");
    assert!(
        body["error"]["message"]
            .as_str()
            .unwrap()
            .contains("request_id")
    );
}

#[tokio::test]
async fn rejects_empty_or_assistant_first() {
    let w = World::new(FakeInference::text("x"));
    let empty = json!({"model": "smollm2-135m-instruct", "max_tokens": 8, "messages": []});
    assert_eq!(w.post(empty, Some(KEY)).await.0, StatusCode::BAD_REQUEST);
    let assistant_first = json!({"model": "smollm2-135m-instruct", "max_tokens": 8,
        "messages": [{"role": "assistant", "content": "hi"}]});
    assert_eq!(
        w.post(assistant_first, Some(KEY)).await.0,
        StatusCode::BAD_REQUEST
    );
    assert_eq!(w.inference.calls(), 0);
    assert_eq!(
        w.auth.calls.load(Ordering::SeqCst),
        0,
        "validation happens before auth"
    );
}

#[tokio::test]
async fn rejects_unknown_model_and_bad_max_tokens() {
    let w = World::new(FakeInference::text("x"));
    let mut r = ask("hi");
    r["model"] = json!("gpt-9");
    assert_eq!(w.post(r, Some(KEY)).await.0, StatusCode::BAD_REQUEST);
    let mut r = ask("hi");
    r["max_tokens"] = json!(0);
    assert_eq!(w.post(r, Some(KEY)).await.0, StatusCode::BAD_REQUEST);
    let mut r = ask("hi");
    r["max_tokens"] = json!(5000);
    assert_eq!(w.post(r, Some(KEY)).await.0, StatusCode::BAD_REQUEST);
}

#[tokio::test]
async fn rejects_over_context_before_reserve() {
    let w = World::new(FakeInference::text("x"));
    let long = "word ".repeat(9000);
    let mut r = ask(&long);
    r["max_tokens"] = json!(100);
    let (status, _, body) = w.post(r, Some(KEY)).await;
    assert_eq!(status, StatusCode::BAD_REQUEST, "{body}");
    assert!(
        w.rl.reserves().is_empty(),
        "no quota reserved for a request that cannot run"
    );
}

#[tokio::test]
async fn rate_limited_429_with_retry_after() {
    let w = World::new(FakeInference::text("x"));
    w.rl.deny_for_ms(2500);
    let (status, headers, body) = w.post(ask("hi"), Some(KEY)).await;
    assert_eq!(status, StatusCode::TOO_MANY_REQUESTS);
    assert_eq!(body["error"]["type"], "rate_limit_error");
    assert_eq!(headers["retry-after"], "3");
    assert_eq!(w.inference.calls(), 0);
}

#[tokio::test]
async fn input_blocked_400() {
    let w = World::new(FakeInference::text("x"));
    let (status, _, _) = w.post(ask("say forbidden-demo-word"), Some(KEY)).await;
    assert_eq!(status, StatusCode::BAD_REQUEST);
    assert_eq!(w.inference.calls(), 0);
}

#[tokio::test]
async fn safety_down_blocks_input_503() {
    let w = World::new(FakeInference::text("x"));
    w.safety.input_down.store(true, Ordering::SeqCst);
    let (status, _, body) = w.post(ask("hi"), Some(KEY)).await;
    assert_eq!(status, StatusCode::SERVICE_UNAVAILABLE);
    assert_eq!(body["error"]["type"], "api_error");
    assert!(w.rl.reserves().is_empty());
}

#[tokio::test]
async fn inference_overloaded_529() {
    let w = World::new(FakeInference::failing(DepError::Rejected(
        "ResourceExhausted".into(),
    )));
    let (status, _, body) = w.post(ask("hi"), Some(KEY)).await;
    assert_eq!(status.as_u16(), 529);
    assert_eq!(body["error"]["type"], "overloaded_error");
    let refunds = w.rl.refunds();
    assert_eq!(refunds.len(), 1, "full reservation returned");
    assert_eq!(refunds[0].output_tokens, 64);
    assert!(
        w.usage.records().is_empty(),
        "nothing generated, nothing billed"
    );
}

#[tokio::test]
async fn tool_call_becomes_tool_use_block() {
    let w = World::new(FakeInference::text(
        "Let me check.<tool_call>{\"name\": \"get_weather\", \"arguments\": {\"city\": \"Paris\"}}</tool_call>",
    ));
    let r = json!({"model": "smollm2-135m-instruct", "max_tokens": 64,
        "tools": [{"name": "get_weather", "input_schema": {"type": "object"}}],
        "messages": [{"role": "user", "content": "Weather in Paris?"}]});
    let (status, _, body) = w.post(r, Some(KEY)).await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert_eq!(body["content"][0]["text"], "Let me check.");
    assert_eq!(body["content"][1]["type"], "tool_use");
    assert_eq!(body["content"][1]["name"], "get_weather");
    assert_eq!(body["content"][1]["input"], json!({"city": "Paris"}));
    assert!(
        body["content"][1]["id"]
            .as_str()
            .unwrap()
            .starts_with("toolu_")
    );
    assert_eq!(body["stop_reason"], "tool_use");
}

#[tokio::test]
async fn stop_sequence_stops_generation() {
    let w = World::new(FakeInference::text(
        "one two STOP three four five six seven",
    ));
    let mut r = ask("count");
    r["stop_sequences"] = json!(["STOP"]);
    let (status, _, body) = w.post(r, Some(KEY)).await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert_eq!(body["content"][0]["text"], "one two ");
    assert_eq!(body["stop_reason"], "stop_sequence");
    assert_eq!(body["stop_sequence"], "STOP");
    assert!(
        w.inference.emitted() < w.inference.script_len(),
        "upstream dropped early"
    );
}

#[tokio::test]
async fn streams_multibyte_text_exactly() {
    let w = World::new(FakeInference::text("Xin chào 👋 Hà Nội"));
    let (_, _, body) = w.post(ask("hi"), Some(KEY)).await;
    assert_eq!(body["content"][0]["text"], "Xin chào 👋 Hà Nội");
}

#[tokio::test]
async fn usage_recorded_once() {
    let w = World::new(FakeInference::text("Paris.").with_cached(16));
    let (_, _, body) = w.post(ask("hi"), Some(KEY)).await;
    tokio::task::yield_now().await;
    let recs = w.usage.records();
    assert_eq!(recs.len(), 1);
    assert_eq!(recs[0].org_id, "acme");
    assert_eq!(
        recs[0].output_tokens as u64,
        body["usage"]["output_tokens"].as_u64().unwrap()
    );
    assert_eq!(
        recs[0].input_tokens as u64,
        body["usage"]["input_tokens"].as_u64().unwrap()
    );
    assert_eq!(recs[0].cached_tokens, 16);
    assert_eq!(body["usage"]["cache_read_input_tokens"], 16);
    assert_eq!(recs[0].stop_reason, "end_turn");
}

#[tokio::test]
async fn refund_after_short_answer() {
    let w = World::new(FakeInference::text("Paris."));
    let (_, _, body) = w.post(ask("hi"), Some(KEY)).await;
    tokio::task::yield_now().await;
    let out = body["usage"]["output_tokens"].as_u64().unwrap() as u32;
    let reserved = w.rl.reserves();
    assert_eq!(reserved.len(), 1);
    assert_eq!(reserved[0].output_tokens, 64);
    assert_eq!(
        w.rl.refunds().iter().map(|c| c.output_tokens).sum::<u32>(),
        64 - out
    );
}

#[tokio::test]
async fn max_tokens_finish_reason() {
    let w = World::new(FakeInference::text("a b c").with_finish(FinishKind::Length));
    let (_, _, body) = w.post(ask("hi"), Some(KEY)).await;
    assert_eq!(body["stop_reason"], "max_tokens");
}

#[tokio::test]
async fn accepts_bearer_authorization() {
    // Recent official SDKs send the key as `Authorization: Bearer <key>`.
    let w = World::new(FakeInference::text("ok"));
    let req = Request::post("/v1/messages")
        .header("content-type", "application/json")
        .header("authorization", format!("Bearer {KEY}"))
        .body(Body::from(ask("hi").to_string()))
        .unwrap();
    let resp = w.app().oneshot(req).await.unwrap();
    assert_eq!(resp.status(), StatusCode::OK);
}
