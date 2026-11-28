use clap::{Parser, Subcommand};

/// Messages API Layer — safety service (keyword/regex stand-in classifier).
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
    #[arg(long, default_value = "127.0.0.1:8103")]
    listen: String,
    /// Blocked word (case-insensitive); repeatable.
    #[arg(long = "block-word", default_values_t = ["forbidden-demo-word".to_string()])]
    words: Vec<String>,
    /// Blocked regex pattern; repeatable.
    #[arg(long = "block-pattern")]
    patterns: Vec<String>,
}

#[tokio::main]
async fn main() -> anyhow::Result<()> {
    let Cmd::Serve(cli) = Cli::parse().cmd;
    let classifier = safety::classifier::Classifier::new(cli.words, cli.patterns)?;
    let listener = tokio::net::TcpListener::bind(&cli.listen).await?;
    eprintln!("safety listening on {}", listener.local_addr()?);
    safety::service::serve(listener, classifier).await
}
