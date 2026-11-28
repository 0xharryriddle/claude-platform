//! API errors in the Anthropic envelope. Messages are safe for clients and
//! carry the request id; details stay in server logs.

use axum::http::{HeaderValue, StatusCode};
use axum::response::{IntoResponse, Response};
use serde_json::json;

#[derive(Debug, Clone)]
pub struct ApiError {
    pub status: StatusCode,
    pub kind: &'static str,
    pub message: String,
    pub retry_after_s: Option<u32>,
}

impl ApiError {
    fn new(status: StatusCode, kind: &'static str, message: impl Into<String>) -> Self {
        Self {
            status,
            kind,
            message: message.into(),
            retry_after_s: None,
        }
    }

    pub fn invalid(message: impl Into<String>) -> Self {
        Self::new(StatusCode::BAD_REQUEST, "invalid_request_error", message)
    }

    pub fn auth() -> Self {
        Self::new(
            StatusCode::UNAUTHORIZED,
            "authentication_error",
            "invalid x-api-key",
        )
    }

    pub fn rate_limited(retry_after_ms: u32) -> Self {
        Self {
            retry_after_s: Some(retry_after_ms.div_ceil(1000).max(1)),
            ..Self::new(
                StatusCode::TOO_MANY_REQUESTS,
                "rate_limit_error",
                "rate limit exceeded",
            )
        }
    }

    pub fn overloaded() -> Self {
        Self::new(
            StatusCode::from_u16(529).expect("valid status"),
            "overloaded_error",
            "overloaded, retry later",
        )
    }

    pub fn unavailable(what: &str) -> Self {
        Self::new(
            StatusCode::SERVICE_UNAVAILABLE,
            "api_error",
            format!("{what} temporarily unavailable"),
        )
    }

    pub fn internal() -> Self {
        Self::new(
            StatusCode::INTERNAL_SERVER_ERROR,
            "api_error",
            "internal error",
        )
    }

    /// The JSON body; `request_id` is appended to the message.
    pub fn body(&self, request_id: &str) -> serde_json::Value {
        json!({"type": "error", "error": {"type": self.kind, "message": format!("{} (request_id: {request_id})", self.message)}})
    }

    pub fn into_response_with(self, request_id: &str) -> Response {
        let mut resp = (self.status, axum::Json(self.body(request_id))).into_response();
        if let Some(s) = self.retry_after_s {
            resp.headers_mut()
                .insert("retry-after", HeaderValue::from(s));
        }
        resp
    }
}
