//! The services `messages` depends on, as traits: real gRPC clients in
//! production (`clients.rs`), fakes in tests.

use futures::stream::BoxStream;
use proto::platform::{Cost, Limits};

#[derive(Debug, Clone, PartialEq)]
pub struct OrgInfo {
    pub org_id: String,
    pub limits: Limits,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Decision {
    pub allowed: bool,
    pub retry_after_ms: u32,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum DepError {
    /// The dependency could not be reached or timed out.
    Unavailable,
    /// The dependency answered with an error; carries the gRPC code name.
    Rejected(String),
}

#[tonic::async_trait]
pub trait AuthClient: Send + Sync {
    async fn verify(&self, key_hash: [u8; 32]) -> Result<Option<OrgInfo>, DepError>;
}

#[tonic::async_trait]
pub trait RateLimitClient: Send + Sync {
    async fn reserve(&self, org: &OrgInfo, cost: Cost) -> Result<Decision, DepError>;
    async fn refund(&self, org: &OrgInfo, cost: Cost);
    async fn lease(&self, org: &OrgInfo, want: Cost) -> Result<Cost, DepError>;
}

#[tonic::async_trait]
pub trait SafetyClient: Send + Sync {
    /// `Some(category)` when the input must be blocked.
    async fn classify_input(&self, text: &str) -> Result<Option<String>, DepError>;
    async fn open_output(&self) -> Result<Box<dyn OutputGuard>, DepError>;
}

#[tonic::async_trait]
pub trait OutputGuard: Send {
    /// `true` when the window of recent output may be sent.
    async fn check(&mut self, window: &str) -> Result<bool, DepError>;
}

#[derive(Debug, Clone)]
pub struct InferRequest {
    pub request_id: String,
    pub token_ids: Vec<u32>,
    pub max_tokens: u32,
    pub temperature: f32,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum FinishKind {
    Stop,
    Length,
    Cancelled,
    Error,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum InferEvent {
    Token(u32),
    Finish {
        reason: FinishKind,
        prompt_tokens: u32,
        cached_tokens: u32,
        output_tokens: u32,
    },
}

pub type InferStream = BoxStream<'static, Result<InferEvent, DepError>>;

#[tonic::async_trait]
pub trait InferenceClient: Send + Sync {
    async fn generate(&self, req: InferRequest) -> Result<InferStream, DepError>;
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct UsageRecord {
    pub request_uuid: uuid::Uuid,
    pub org_id: String,
    pub model: String,
    pub input_tokens: u32,
    pub cached_tokens: u32,
    pub output_tokens: u32,
    pub stop_reason: String,
}

pub trait UsageSink: Send + Sync {
    /// Must not block: the request path calls it on completion.
    fn record(&self, usage: UsageRecord);
}
