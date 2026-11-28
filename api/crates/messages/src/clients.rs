//! The dependency traits over real gRPC channels.

use futures::StreamExt;
use proto::inference::{GenerateRequest, Reason, gateway_client::GatewayClient, generate_event::E};
use proto::platform::{
    ClassifyInputRequest, Cost, LeaseRequest, OutputWindow, RefundRequest, ReserveRequest,
    VerifyKeyRequest, auth_client::AuthClient as AuthRpc,
    rate_limit_client::RateLimitClient as RateLimitRpc, safety_client::SafetyClient as SafetyRpc,
};
use tokio::sync::mpsc;
use tokio_stream::wrappers::ReceiverStream;
use tonic::transport::Channel;

use crate::deps::*;

fn channel(url: &str) -> anyhow::Result<Channel> {
    Ok(Channel::from_shared(url.to_string())?.connect_lazy())
}

/// gRPC status → `DepError::Rejected(code name)`; unreachable peers surface as code `Unavailable`.
fn rejected(s: tonic::Status) -> DepError {
    DepError::Rejected(format!("{:?}", s.code()))
}

pub struct GrpcAuth(AuthRpc<Channel>);

impl GrpcAuth {
    pub fn new(url: &str) -> anyhow::Result<Self> {
        Ok(Self(AuthRpc::new(channel(url)?)))
    }
}

#[tonic::async_trait]
impl AuthClient for GrpcAuth {
    async fn verify(&self, key_hash: [u8; 32]) -> Result<Option<OrgInfo>, DepError> {
        let r = self
            .0
            .clone()
            .verify_key(VerifyKeyRequest {
                key_sha256: key_hash.to_vec(),
            })
            .await
            .map_err(|_| DepError::Unavailable)?
            .into_inner();
        Ok(r.valid.then(|| OrgInfo {
            org_id: r.org_id,
            limits: r.limits.unwrap_or_default(),
        }))
    }
}

pub struct GrpcRateLimit(RateLimitRpc<Channel>);

impl GrpcRateLimit {
    pub fn new(url: &str) -> anyhow::Result<Self> {
        Ok(Self(RateLimitRpc::new(channel(url)?)))
    }
}

#[tonic::async_trait]
impl RateLimitClient for GrpcRateLimit {
    async fn reserve(&self, org: &OrgInfo, cost: Cost) -> Result<Decision, DepError> {
        let req = ReserveRequest {
            org_id: org.org_id.clone(),
            limits: Some(org.limits),
            cost: Some(cost),
        };
        let r = self
            .0
            .clone()
            .reserve(req)
            .await
            .map_err(|_| DepError::Unavailable)?
            .into_inner();
        Ok(Decision {
            allowed: r.allowed,
            retry_after_ms: r.retry_after_ms,
        })
    }

    async fn refund(&self, org: &OrgInfo, cost: Cost) {
        let req = RefundRequest {
            org_id: org.org_id.clone(),
            limits: Some(org.limits),
            cost: Some(cost),
        };
        if let Err(e) = self.0.clone().refund(req).await {
            eprintln!(
                "messages: refund failed for {}: {}",
                org.org_id,
                e.message()
            );
        }
    }

    async fn lease(&self, org: &OrgInfo, want: Cost) -> Result<Cost, DepError> {
        let req = LeaseRequest {
            org_id: org.org_id.clone(),
            limits: Some(org.limits),
            want: Some(want),
        };
        let r = self
            .0
            .clone()
            .lease(req)
            .await
            .map_err(|_| DepError::Unavailable)?
            .into_inner();
        Ok(r.granted.unwrap_or_default())
    }
}

pub struct GrpcSafety(SafetyRpc<Channel>);

impl GrpcSafety {
    pub fn new(url: &str) -> anyhow::Result<Self> {
        Ok(Self(SafetyRpc::new(channel(url)?)))
    }
}

/// One bidirectional stream per response: send a window, await its verdict.
struct GrpcGuard {
    tx: mpsc::Sender<OutputWindow>,
    verdicts: tonic::Streaming<proto::platform::Verdict>,
    seq: u64,
}

#[tonic::async_trait]
impl OutputGuard for GrpcGuard {
    async fn check(&mut self, window: &str) -> Result<bool, DepError> {
        self.seq += 1;
        let seq = self.seq;
        self.tx
            .send(OutputWindow {
                seq,
                text: window.to_string(),
            })
            .await
            .map_err(|_| DepError::Unavailable)?;
        match self.verdicts.message().await {
            Ok(Some(v)) if v.seq == seq => Ok(v.allowed),
            _ => Err(DepError::Unavailable),
        }
    }
}

#[tonic::async_trait]
impl SafetyClient for GrpcSafety {
    async fn classify_input(&self, text: &str) -> Result<Option<String>, DepError> {
        let req = ClassifyInputRequest {
            request_id: String::new(),
            text: text.to_string(),
        };
        let v = self
            .0
            .clone()
            .classify_input(req)
            .await
            .map_err(|_| DepError::Unavailable)?
            .into_inner();
        Ok((!v.allowed).then_some(v.category))
    }

    async fn open_output(&self) -> Result<Box<dyn OutputGuard>, DepError> {
        let (tx, rx) = mpsc::channel(4);
        let verdicts = self
            .0
            .clone()
            .classify_output(ReceiverStream::new(rx))
            .await
            .map_err(|_| DepError::Unavailable)?
            .into_inner();
        Ok(Box::new(GrpcGuard {
            tx,
            verdicts,
            seq: 0,
        }))
    }
}

pub struct GrpcInference(GatewayClient<Channel>);

impl GrpcInference {
    pub fn new(url: &str) -> anyhow::Result<Self> {
        Ok(Self(GatewayClient::new(channel(url)?)))
    }
}

fn finish_kind(r: Reason) -> FinishKind {
    match r {
        Reason::Stop => FinishKind::Stop,
        Reason::Length => FinishKind::Length,
        Reason::Cancelled => FinishKind::Cancelled,
        Reason::Error => FinishKind::Error,
    }
}

#[tonic::async_trait]
impl InferenceClient for GrpcInference {
    async fn generate(&self, req: InferRequest) -> Result<InferStream, DepError> {
        let r = GenerateRequest {
            request_id: req.request_id,
            token_ids: req.token_ids,
            max_tokens: req.max_tokens,
            temperature: req.temperature,
            seed: 0,
        };
        let stream = self
            .0
            .clone()
            .generate(r)
            .await
            .map_err(rejected)?
            .into_inner();
        Ok(stream
            .map(|item| match item {
                Ok(ev) => match ev.e {
                    Some(E::TokenId(t)) => Ok(InferEvent::Token(t)),
                    Some(E::Finish(f)) => Ok(InferEvent::Finish {
                        reason: finish_kind(f.reason()),
                        prompt_tokens: f.prompt_tokens,
                        cached_tokens: f.cached_tokens,
                        output_tokens: f.output_tokens,
                    }),
                    None => Err(DepError::Rejected("Internal".into())),
                },
                Err(s) => Err(rejected(s)),
            })
            .boxed())
    }
}
