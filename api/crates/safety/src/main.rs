use clap::Parser;

/// Messages API Layer — safety service (keyword/regex stand-in classifier).
#[derive(Parser)]
struct Cli {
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
    let cli = Cli::parse();
    let classifier = safety::classifier::Classifier::new(cli.words, cli.patterns)?;
    let listener = tokio::net::TcpListener::bind(&cli.listen).await?;
    eprintln!("safety listening on {}", listener.local_addr()?);
    safety::service::serve(listener, classifier).await
}
