use std::path::PathBuf;
use std::sync::Arc;

use clap::Parser;
use messages::app::{AppConfig, AppState, router};
use messages::clients::{GrpcAuth, GrpcInference, GrpcRateLimit, GrpcSafety};
use messages::deps::{UsageRecord, UsageSink};
use messages::tokenizer::Tokenizer;

/// Messages API Layer — the `messages` service (POST /v1/messages).
#[derive(Parser)]
struct Cli {
    #[arg(long, default_value = "127.0.0.1:8080")]
    listen: String,
    #[arg(long, default_value = "http://127.0.0.1:8101")]
    auth: String,
    #[arg(long, default_value = "http://127.0.0.1:8102")]
    ratelimit: String,
    #[arg(long, default_value = "http://127.0.0.1:8103")]
    safety: String,
    #[arg(long, default_value = "http://127.0.0.1:7000")]
    inference: String,
    #[arg(
        long,
        env = "TOKENIZER_PATH",
        default_value = "../inference/models/smollm2-135m/tokenizer.json"
    )]
    tokenizer: PathBuf,
}

/// Until the billing outbox exists, usage goes to the log.
struct LogUsage;

impl UsageSink for LogUsage {
    fn record(&self, u: UsageRecord) {
        eprintln!(
            "usage {} org={} in={} cached={} out={} stop={}",
            u.request_uuid,
            u.org_id,
            u.input_tokens,
            u.cached_tokens,
            u.output_tokens,
            u.stop_reason
        );
    }
}

#[tokio::main]
async fn main() -> anyhow::Result<()> {
    let cli = Cli::parse();
    let state = AppState {
        tokenizer: Arc::new(Tokenizer::from_file(&cli.tokenizer)?),
        auth: Arc::new(GrpcAuth::new(&cli.auth)?),
        ratelimit: Arc::new(GrpcRateLimit::new(&cli.ratelimit)?),
        safety: Arc::new(GrpcSafety::new(&cli.safety)?),
        inference: Arc::new(GrpcInference::new(&cli.inference)?),
        usage: Arc::new(LogUsage),
        local: Default::default(),
        cfg: AppConfig::default(),
    };
    let listener = tokio::net::TcpListener::bind(&cli.listen).await?;
    eprintln!("messages listening on http://{}", listener.local_addr()?);
    axum::serve(listener, router(Arc::new(state)))
        .with_graceful_shutdown(common::shutdown::signal())
        .await?;
    Ok(())
}
