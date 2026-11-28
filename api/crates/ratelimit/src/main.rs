use clap::{Parser, Subcommand};

/// Messages API Layer — ratelimit service.
#[derive(Parser)]
struct Cli {
    #[command(subcommand)]
    cmd: Cmd,
}

#[derive(Subcommand)]
enum Cmd {
    /// Serve over gRPC.
    Serve(ServeArgs),
}

#[derive(clap::Args)]
struct ServeArgs {
    #[arg(long, default_value = "127.0.0.1:8102")]
    listen: String,
    #[arg(long, env = "REDIS_URL", default_value = "redis://127.0.0.1:6379")]
    redis_url: String,
    #[arg(long, default_value = "rl:")]
    key_prefix: String,
}

#[tokio::main]
async fn main() -> anyhow::Result<()> {
    let Cmd::Serve(cli) = Cli::parse().cmd;
    let limiter = ratelimit::redis_limiter::Limiter::new(&cli.redis_url, &cli.key_prefix).await?;
    let listener = tokio::net::TcpListener::bind(&cli.listen).await?;
    eprintln!("ratelimit listening on {}", listener.local_addr()?);
    ratelimit::service::serve(listener, limiter).await
}
