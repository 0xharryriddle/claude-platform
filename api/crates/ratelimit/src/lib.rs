//! Messages API Layer — ratelimit service: per-org token buckets in Redis.

pub mod bucket;
pub mod redis_limiter;
pub mod service;

/// Outcome of a reservation.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Decision {
    pub allowed: bool,
    pub retry_after_ms: u32,
}
