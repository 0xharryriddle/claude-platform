use std::path::PathBuf;
use std::sync::Arc;

use clap::{Parser, Subcommand};
use messages::app::{AppConfig, AppState, router};
use messages::clients::{GrpcAuth, GrpcInference, GrpcRateLimit, GrpcSafety};
use messages::tokenizer::Tokenizer;
use messages::usage::PgUsageSink;

/// Messages API Layer — the `messages` service (POST /v1/messages).
#[derive(Parser)]
struct Cli {
    #[command(subcommand)]
    cmd: Cmd,
}

#[derive(Subcommand)]
enum Cmd {
    /// Serve the HTTP API.
    Serve(ServeArgs),
}

#[derive(clap::Args)]
struct ServeArgs {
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
    #[arg(
        long,
        env = "DATABASE_URL",
        default_value = "postgres://platform:platform@127.0.0.1:5432/platform"
    )]
    database_url: String,
}

#[tokio::main]
async fn main() -> anyhow::Result<()> {
    let Cmd::Serve(cli) = Cli::parse().cmd;
    let db = common::db::connect(&cli.database_url).await?;
    messages::usage::migrate(&db, "messages").await?;
    let state = AppState {
        tokenizer: Arc::new(Tokenizer::from_file(&cli.tokenizer)?),
        auth: Arc::new(GrpcAuth::new(&cli.auth)?),
        ratelimit: Arc::new(GrpcRateLimit::new(&cli.ratelimit)?),
        safety: Arc::new(GrpcSafety::new(&cli.safety)?),
        inference: Arc::new(GrpcInference::new(&cli.inference)?),
        usage: Arc::new(PgUsageSink::start(db, "messages", 10_000)),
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
