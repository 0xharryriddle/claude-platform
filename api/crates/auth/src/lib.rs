//! Messages API Layer — auth service: API keys stored as SHA-256 hashes,
//! verified over gRPC.

pub mod keys;
pub mod service;
pub mod store;
