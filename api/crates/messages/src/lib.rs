//! Messages API Layer: the `messages` service (HTTP front of the platform).

pub mod app;
pub mod deps;
pub mod error;
#[cfg(any(test, feature = "fakes"))]
pub mod fakes;
pub mod pipeline;
pub mod stream;
pub mod template;
pub mod tokenizer;
pub mod types;
