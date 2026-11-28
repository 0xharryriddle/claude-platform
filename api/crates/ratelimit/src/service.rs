//! gRPC front of the limiter.

use std::sync::Arc;

use proto::platform::rate_limit_server::{RateLimit, RateLimitServer};
use proto::platform::{
    Cost, Empty, LeaseRequest, LeaseResponse, Limits, RefundRequest, ReserveRequest,
    ReserveResponse,
};
use tokio::net::TcpListener;
use tokio_stream::wrappers::TcpListenerStream;
use tonic::{Request, Response, Status};

use crate::redis_limiter::Limiter;

/// How long a caller may spend a lease before it must ask again.
pub const LEASE_TTL_MS: u32 = 1000;

pub struct RateLimitService {
    limiter: Arc<Limiter>,
}

fn required(limits: Option<Limits>, cost: Option<Cost>) -> Result<(Limits, Cost), Status> {
    match (limits, cost) {
        (Some(l), Some(c)) => Ok((l, c)),
        _ => Err(Status::invalid_argument("limits and cost are required")),
    }
}

fn unavailable(e: anyhow::Error) -> Status {
    eprintln!("ratelimit: redis error: {e:#}");
    Status::unavailable("rate limit store unavailable")
}

#[tonic::async_trait]
impl RateLimit for RateLimitService {
    async fn reserve(
        &self,
        request: Request<ReserveRequest>,
    ) -> Result<Response<ReserveResponse>, Status> {
        let r = request.into_inner();
        let (limits, cost) = required(r.limits, r.cost)?;
        let d = self
            .limiter
            .reserve(&r.org_id, &limits, &cost)
            .await
            .map_err(unavailable)?;
        Ok(Response::new(ReserveResponse {
            allowed: d.allowed,
            retry_after_ms: d.retry_after_ms,
        }))
    }

    async fn refund(&self, request: Request<RefundRequest>) -> Result<Response<Empty>, Status> {
        let r = request.into_inner();
        let (limits, cost) = required(r.limits, r.cost)?;
        self.limiter
            .refund(&r.org_id, &limits, &cost)
            .await
            .map_err(unavailable)?;
        Ok(Response::new(Empty {}))
    }

    async fn lease(
        &self,
        request: Request<LeaseRequest>,
    ) -> Result<Response<LeaseResponse>, Status> {
        let r = request.into_inner();
        let (limits, want) = required(r.limits, r.want)?;
        let granted = self
            .limiter
            .lease(&r.org_id, &limits, &want)
            .await
            .map_err(unavailable)?;
        Ok(Response::new(LeaseResponse {
            granted: Some(granted),
            ttl_ms: LEASE_TTL_MS,
        }))
    }
}

pub async fn serve(listener: TcpListener, limiter: Limiter) -> anyhow::Result<()> {
    let svc = RateLimitServer::new(RateLimitService {
        limiter: Arc::new(limiter),
    });
    tonic::transport::Server::builder()
        .add_service(svc)
        .serve_with_incoming_shutdown(TcpListenerStream::new(listener), common::shutdown::signal())
        .await?;
    Ok(())
}
