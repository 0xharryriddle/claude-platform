use std::path::PathBuf;

use clap::{Parser, ValueEnum};

#[derive(Debug, Clone, Copy, PartialEq, Eq, ValueEnum)]
pub enum Role {
    Gateway,
    Prefill,
    Decode,
    Bench,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, ValueEnum)]
pub enum AttnKind {
    Gather,
    Paged,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, ValueEnum)]
pub enum Route {
    Score,
    Rr,
}

/// Mini inference cluster. One binary, role chosen by `--role`.
#[derive(Debug, Clone, Parser)]
#[command(name = "inference", version)]
pub struct Args {
    #[arg(long, value_enum)]
    pub role: Role,
    /// Address to listen on (gateway/prefill/decode).
    #[arg(long, default_value = "127.0.0.1:7000")]
    pub listen: String,
    #[arg(long, default_value = "models/smollm2-135m")]
    pub model_dir: PathBuf,
    /// Number of 16-token KV blocks in this node's pool.
    #[arg(long, default_value_t = 512)]
    pub kv_blocks: usize,
    #[arg(long, value_enum, default_value_t = AttnKind::Gather)]
    pub attn: AttnKind,
    /// Token budget per scheduler step (decode first, rest chunked prefill).
    #[arg(long, default_value_t = 256)]
    pub step_tokens: usize,
    /// Seconds a backpressure-paused sequence may hold KV before cancellation.
    #[arg(long, default_value_t = 60)]
    pub pause_timeout: u64,
    #[arg(long)]
    pub no_prefix_cache: bool,
    /// Use the fake model (tests and smoke runs without weights).
    #[arg(long)]
    pub fake_model: bool,
    /// Gateway: decode node addresses.
    #[arg(long, value_delimiter = ',')]
    pub nodes: Vec<String>,
    /// Gateway: prefill node address.
    #[arg(long)]
    pub prefill_addr: Option<String>,
    /// Gateway: uncached tokens above this go through remote prefill.
    #[arg(long, default_value_t = 256)]
    pub prefill_threshold: usize,
    #[arg(long, value_enum, default_value_t = Route::Score)]
    pub route: Route,
    #[arg(long, default_value_t = 1.0)]
    pub alpha: f64,
    #[arg(long, default_value_t = 1.0)]
    pub beta: f64,
    /// Gateway: shed load when every node's queue exceeds this.
    #[arg(long, default_value_t = 8192)]
    pub max_queue_tokens: usize,
    /// Bench: gateway address.
    #[arg(long, default_value = "http://127.0.0.1:7000")]
    pub target: String,
    /// Bench: run kernel micro-benchmarks instead of the cluster benchmark.
    #[arg(long)]
    pub micro: bool,
    /// Bench: concurrent in-flight requests.
    #[arg(long, default_value_t = 8)]
    pub batch: usize,
    #[arg(long, default_value_t = 64)]
    pub requests: usize,
    /// Bench: fraction of requests sharing a common prefix.
    #[arg(long, default_value_t = 0.8)]
    pub shared_prefix: f64,
    /// Bench: fraction of clients that read slowly.
    #[arg(long, default_value_t = 0.0)]
    pub slow_readers: f64,
}

#[cfg(test)]
mod tests {
    use super::*;
    use clap::Parser;

    #[test]
    fn cli_parses_defaults() {
        let a = Args::try_parse_from(["inference", "--role", "decode"]).unwrap();
        assert_eq!(a.role, Role::Decode);
        assert_eq!(a.kv_blocks, 512);
        assert_eq!(a.step_tokens, 256);
        assert_eq!(a.prefill_threshold, 256);
        assert_eq!(a.pause_timeout, 60);
        assert_eq!(a.attn, AttnKind::Gather);
        assert_eq!(a.route, Route::Score);
    }
}
