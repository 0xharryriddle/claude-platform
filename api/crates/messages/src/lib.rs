//! Messages API Layer: the `messages` service (HTTP front of the platform).

pub mod app;
pub mod clients;
pub mod deps;
pub mod error;
#[cfg(any(test, feature = "fakes"))]
pub mod fakes;
pub mod local;
pub mod pipeline;
pub mod sse;
pub mod stream;
pub mod template;
pub mod tokenizer;
pub mod types;
pub mod usage;
