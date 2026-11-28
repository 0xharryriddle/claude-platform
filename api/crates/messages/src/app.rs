//! The HTTP application: `POST /v1/messages`.
//!
//! Order matters (cheap checks first, quota last): parse and validate →
//! authenticate → render + tokenise ∥ input safety → context limit →
//! reserve quota → call the Inference Layer → stream or collect.

use std::sync::Arc;
use std::time::Duration;

use axum::Router;
use axum::body::Bytes;
use axum::extract::State;
use axum::http::{HeaderMap, HeaderValue};
use axum::response::{IntoResponse, Response};
use axum::routing::post;
use futures::{Stream, StreamExt};
use proto::platform::Cost;
use sha2::{Digest, Sha256};
use uuid::Uuid;

use crate::deps::{
    AuthClient, DepError, InferRequest, InferenceClient, OrgInfo, RateLimitClient, SafetyClient,
    UsageRecord, UsageSink,
};
use crate::error::ApiError;
use crate::local::Local;
use crate::pipeline::{self, ApiEvent, BlockKind, PipelineCtx, Settle};
use crate::template;
use crate::tokenizer::Tokenizer;
use crate::types::{
    Content, MessageResponse, MessagesRequest, ResponseBlock, Role, System, ToolChoice,
};

#[derive(Debug, Clone)]
pub struct AppConfig {
    pub model: String,
    pub max_tokens_limit: u32,
    pub context_limit: usize,
    pub ping_interval: Duration,
    pub holdback_tokens: usize,
    /// A rate-limit call slower than this fails open.
    pub ratelimit_timeout: Duration,
    /// Share of each org limit leased for local spending.
    pub lease_fraction: f64,
    pub lease_ttl: Duration,
}

impl Default for AppConfig {
    fn default() -> Self {
        Self {
            model: "smollm2-135m-instruct".into(),
            max_tokens_limit: 4096,
            context_limit: 8192,
            ping_interval: Duration::from_secs(15),
            holdback_tokens: 8,
            ratelimit_timeout: Duration::from_millis(5),
            lease_fraction: 0.05,
            lease_ttl: Duration::from_secs(1),
        }
    }
}

pub struct AppState {
    pub tokenizer: Arc<Tokenizer>,
    pub auth: Arc<dyn AuthClient>,
    pub ratelimit: Arc<dyn RateLimitClient>,
    pub safety: Arc<dyn SafetyClient>,
    pub inference: Arc<dyn InferenceClient>,
    pub usage: Arc<dyn UsageSink>,
    pub local: Local,
    pub cfg: AppConfig,
}

pub fn router(state: Arc<AppState>) -> Router {
    Router::new()
        .route("/v1/messages", post(create_message))
        .with_state(state)
}

/// The API key from `x-api-key`, or from `Authorization: Bearer <key>`
/// (what recent official SDKs send).
fn api_key(headers: &HeaderMap) -> Option<&str> {
    let header = |name| {
        headers
            .get(name)
            .and_then(|v: &HeaderValue| v.to_str().ok())
    };
    header("x-api-key").or_else(|| header("authorization")?.strip_prefix("Bearer "))
}

pub fn key_hash(key: &str) -> [u8; 32] {
    Sha256::digest(key.as_bytes()).into()
}

async fn create_message(
    State(s): State<Arc<AppState>>,
    headers: HeaderMap,
    body: Bytes,
) -> Response {
    let rid = format!("req_{}", Uuid::new_v4().simple());
    let mut resp = match handle(&s, &headers, &body, &rid).await {
        Ok(r) => r,
        Err(e) => e.into_response_with(&rid),
    };
    if let Ok(v) = HeaderValue::from_str(&rid) {
        resp.headers_mut().insert("request-id", v);
    }
    resp
}

async fn handle(
    s: &Arc<AppState>,
    headers: &HeaderMap,
    body: &[u8],
    rid: &str,
) -> Result<Response, ApiError> {
    let req: MessagesRequest = serde_json::from_slice(body)
        .map_err(|e| ApiError::invalid(format!("invalid request body: {e}")))?;
    validate(&req, &s.cfg)?;
    let key = api_key(headers).ok_or_else(ApiError::auth)?;
    let org = authenticate(s, key).await?;

    let prompt = template::render(&req);
    let tokenizer = s.tokenizer.clone();
    let encode = tokio::task::spawn_blocking(move || tokenizer.encode(&prompt));
    let text = input_text(&req);
    let (ids, verdict) = tokio::join!(encode, s.safety.classify_input(&text));
    let ids = ids.map_err(|_| ApiError::internal())?;
    match verdict {
        Ok(None) => {}
        Ok(Some(category)) => {
            return Err(ApiError::invalid(format!(
                "input rejected by safety policy ({category})"
            )));
        }
        Err(_) => return Err(ApiError::unavailable("safety service")), // fail closed on input
    }
    if ids.len() + req.max_tokens as usize > s.cfg.context_limit {
        return Err(ApiError::invalid(format!(
            "prompt ({} tokens) + max_tokens ({}) exceeds the context limit of {} tokens",
            ids.len(),
            req.max_tokens,
            s.cfg.context_limit
        )));
    }
    let input_tokens = ids.len() as u32;
    let reserved_output = reserve(s, &org, input_tokens, req.max_tokens).await?;

    let mut settle = Settle {
        ratelimit: s.ratelimit.clone(),
        usage: s.usage.clone(),
        record: UsageRecord {
            request_uuid: Uuid::new_v4(),
            org_id: org.org_id.clone(),
            model: req.model.clone(),
            input_tokens,
            cached_tokens: 0,
            output_tokens: 0,
            stop_reason: String::new(),
        },
        org,
        reserved_output,
        generated: false,
    };
    let infer = InferRequest {
        request_id: rid.to_string(),
        token_ids: ids,
        max_tokens: req.max_tokens,
        temperature: req.temperature.unwrap_or(1.0),
    };
    let upstream = match s.inference.generate(infer).await {
        Ok(u) => u,
        Err(e) => {
            settle.refund_now().await; // nothing generated: return the reservation, bill nothing
            return Err(inference_error(e));
        }
    };
    settle.generated = true;
    let ctx = PipelineCtx {
        message_id: format!("msg_{}", Uuid::new_v4().simple()),
        tokenizer: s.tokenizer.clone(),
        stop_sequences: req.stop_sequences.clone(),
        tools_enabled: !req.tools.is_empty() && req.tool_choice != Some(ToolChoice::None),
        input_tokens,
        guard: match s.safety.open_output().await {
            Ok(g) => Some(g),
            Err(e) => {
                eprintln!("messages: output safety unavailable ({e:?}), failing open");
                None
            }
        },
        holdback_tokens: s.cfg.holdback_tokens,
        settle,
    };
    let events = pipeline::run(ctx, upstream);
    if req.stream {
        Ok(crate::sse::to_sse(events, req.model.clone(), s.cfg.ping_interval).into_response())
    } else {
        collect(events, &req.model).await
    }
}

fn validate(req: &MessagesRequest, cfg: &AppConfig) -> Result<(), ApiError> {
    if req.model != cfg.model {
        return Err(ApiError::invalid(format!(
            "model {:?} is not served here; use {:?}",
            req.model, cfg.model
        )));
    }
    if req.max_tokens == 0 || req.max_tokens > cfg.max_tokens_limit {
        return Err(ApiError::invalid(format!(
            "max_tokens must be between 1 and {}",
            cfg.max_tokens_limit
        )));
    }
    match req.messages.first() {
        None => return Err(ApiError::invalid("messages must not be empty")),
        Some(m) if m.role != Role::User => {
            return Err(ApiError::invalid(
                "the first message must have role \"user\"",
            ));
        }
        _ => {}
    }
    if let Some(t) = req.temperature
        && !(0.0..=1.0).contains(&t)
    {
        return Err(ApiError::invalid("temperature must be between 0 and 1"));
    }
    Ok(())
}

async fn authenticate(s: &AppState, key: &str) -> Result<OrgInfo, ApiError> {
    let hash = key_hash(key);
    if let Some(cached) = s.local.auth.get(&hash) {
        return cached.ok_or_else(ApiError::auth);
    }
    match s.auth.verify(hash).await {
        Ok(found) => {
            s.local.auth.put(hash, found.clone());
            found.ok_or_else(ApiError::auth)
        }
        // auth is down: keys verified earlier keep working, new ones cannot be checked
        Err(_) => s
            .local
            .auth
            .stale(&hash)
            .ok_or_else(|| ApiError::unavailable("authentication service")),
    }
}

/// Returns the output tokens actually reserved (0 when the limiter failed open).
/// Local first: a recent 429 answers without a call, a live lease pays
/// without a call; otherwise ask ratelimit, giving up after a few ms.
async fn reserve(
    s: &Arc<AppState>,
    org: &OrgInfo,
    input_tokens: u32,
    max_tokens: u32,
) -> Result<u32, ApiError> {
    let id = &org.org_id;
    let l = org.limits;
    // a request bigger than a whole minute of quota can never succeed: say so,
    // and keep it out of the deny cache so it cannot lock the org out
    if input_tokens > l.input_tpm || max_tokens > l.output_tpm || l.rpm == 0 {
        return Err(ApiError::invalid(format!(
            "request needs {input_tokens} input and {max_tokens} output tokens; \
             your limits are {} input and {} output tokens per minute",
            l.input_tpm, l.output_tpm
        )));
    }
    if let Some(ms) = s.local.quota.deny_remaining_ms(id) {
        return Err(ApiError::rate_limited(ms));
    }
    let cost = Cost {
        requests: 1,
        input_tokens,
        output_tokens: max_tokens,
    };
    if s.local.quota.try_spend(id, cost) {
        return Ok(max_tokens);
    }
    match tokio::time::timeout(s.cfg.ratelimit_timeout, s.ratelimit.reserve(org, cost)).await {
        Ok(Ok(d)) if d.allowed => {
            fetch_lease(s, org);
            Ok(max_tokens)
        }
        Ok(Ok(d)) => {
            s.local.quota.set_deny(id, d.retry_after_ms);
            Err(ApiError::rate_limited(d.retry_after_ms))
        }
        Ok(Err(_)) | Err(_) => {
            eprintln!("messages: ratelimit unavailable or slow, failing open for {id}");
            Ok(0)
        }
    }
}

/// Leases a slice of the org's limits in the background for the next requests.
fn fetch_lease(s: &Arc<AppState>, org: &OrgInfo) {
    if !s.local.quota.should_lease(&org.org_id) {
        return;
    }
    let f = s.cfg.lease_fraction;
    let part = |limit: u32| (limit as f64 * f) as u32;
    let want = Cost {
        requests: part(org.limits.rpm),
        input_tokens: part(org.limits.input_tpm),
        output_tokens: part(org.limits.output_tpm),
    };
    let (s, org) = (s.clone(), org.clone());
    tokio::spawn(async move {
        let granted = s.ratelimit.lease(&org, want).await.unwrap_or_default();
        s.local
            .quota
            .add_lease(&org.org_id, granted, s.cfg.lease_ttl);
    });
}

fn inference_error(e: DepError) -> ApiError {
    match e {
        DepError::Unavailable => ApiError::overloaded(),
        DepError::Rejected(code) => match code.as_str() {
            "ResourceExhausted" | "Unavailable" => ApiError::overloaded(),
            "InvalidArgument" => ApiError::invalid("the inference layer rejected the request"),
            _ => ApiError::internal(),
        },
    }
}

/// Text the input classifier sees: system prompt and every message.
fn input_text(req: &MessagesRequest) -> String {
    let system = match &req.system {
        Some(System::Text(t)) => t.clone(),
        Some(System::Blocks(b)) => Content::Blocks(b.clone()).plain_text(),
        None => String::new(),
    };
    std::iter::once(system)
        .chain(req.messages.iter().map(|m| m.content.plain_text()))
        .collect::<Vec<_>>()
        .join("\n")
}

/// Folds the event stream into one `Message` (non-streaming requests).
async fn collect(events: impl Stream<Item = ApiEvent>, model: &str) -> Result<Response, ApiError> {
    let mut events = std::pin::pin!(events);
    let mut resp = MessageResponse {
        id: String::new(),
        kind: "message",
        role: Role::Assistant,
        model: model.to_string(),
        content: Vec::new(),
        stop_reason: None,
        stop_sequence: None,
        usage: Default::default(),
    };
    let mut json_buf = String::new();
    while let Some(ev) = events.next().await {
        match ev {
            ApiEvent::MessageStart { id, input_tokens } => {
                resp.id = id;
                resp.usage.input_tokens = input_tokens;
            }
            ApiEvent::BlockStart { block, .. } => resp.content.push(match block {
                BlockKind::Text => ResponseBlock::Text {
                    text: String::new(),
                },
                BlockKind::ToolUse { id, name } => {
                    json_buf.clear();
                    ResponseBlock::ToolUse {
                        id,
                        name,
                        input: serde_json::Value::Null,
                    }
                }
            }),
            ApiEvent::TextDelta { index, text } => {
                if let Some(ResponseBlock::Text { text: t }) = resp.content.get_mut(index) {
                    t.push_str(&text);
                }
            }
            ApiEvent::InputJsonDelta { partial_json, .. } => json_buf.push_str(&partial_json),
            ApiEvent::BlockStop { index } => {
                if let Some(ResponseBlock::ToolUse { input, .. }) = resp.content.get_mut(index) {
                    *input = serde_json::from_str(&json_buf).unwrap_or(serde_json::Value::Null);
                }
            }
            ApiEvent::MessageDelta {
                stop_reason,
                stop_sequence,
                usage,
            } => {
                resp.stop_reason = Some(stop_reason);
                resp.stop_sequence = stop_sequence;
                resp.usage = usage;
            }
            ApiEvent::MessageStop | ApiEvent::Ping => {}
            ApiEvent::Error { kind, .. } => {
                return Err(if kind == "overloaded_error" {
                    ApiError::overloaded()
                } else {
                    ApiError::internal()
                });
            }
        }
    }
    Ok(axum::Json(resp).into_response())
}
