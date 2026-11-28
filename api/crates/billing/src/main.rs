use std::time::Duration;

use billing::relay::{Prices, migrate_ledger, relay_once};
use clap::{Parser, Subcommand};

const OUTBOX_SCHEMA: &str = "messages";
const LEDGER_SCHEMA: &str = "billing";

/// Messages API Layer — billing relay and reconciliation.
#[derive(Parser)]
struct Cli {
    #[arg(
        long,
        env = "DATABASE_URL",
        default_value = "postgres://platform:platform@127.0.0.1:5432/platform"
    )]
    database_url: String,
    #[command(subcommand)]
    cmd: Cmd,
}

#[derive(Subcommand)]
enum Cmd {
    /// Move usage from the outbox into the ledger, forever.
    Relay {
        #[arg(long, default_value_t = 500)]
        interval_ms: u64,
        /// Micro-USD per uncached input token.
        #[arg(long, default_value_t = 3)]
        price_input: i64,
        /// Micro-USD per cached input token.
        #[arg(long, default_value_t = 1)]
        price_cached: i64,
        /// Micro-USD per output token.
        #[arg(long, default_value_t = 15)]
        price_output: i64,
    },
    /// Compare relayed outbox rows with the ledger.
    Reconcile,
}

#[tokio::main]
async fn main() -> anyhow::Result<()> {
    let cli = Cli::parse();
    let mut client = common::db::connect(&cli.database_url).await?;
    messages_outbox_ready(&client).await?;
    migrate_ledger(&client, LEDGER_SCHEMA).await?;
    match cli.cmd {
        Cmd::Relay {
            interval_ms,
            price_input,
            price_cached,
            price_output,
        } => {
            let prices = Prices {
                input: price_input,
                cached: price_cached,
                output: price_output,
            };
            eprintln!("billing relay running every {interval_ms} ms");
            let mut tick = tokio::time::interval(Duration::from_millis(interval_ms));
            loop {
                tokio::select! {
                    _ = tick.tick() => {}
                    _ = common::shutdown::signal() => return Ok(()),
                }
                loop {
                    match relay_once(&mut client, OUTBOX_SCHEMA, LEDGER_SCHEMA, prices, 100).await {
                        Ok(0) => break,
                        Ok(n) => eprintln!("billing: relayed {n} usage records"),
                        Err(e) => {
                            eprintln!("billing: relay failed, retrying next tick: {e:#}");
                            break;
                        }
                    }
                }
            }
        }
        Cmd::Reconcile => {
            let r = billing::reconcile::reconcile(&client, OUTBOX_SCHEMA, LEDGER_SCHEMA).await?;
            println!(
                "outbox tokens (input, cached, output): {:?}",
                r.outbox_tokens
            );
            println!(
                "ledger tokens (input, cached, output): {:?}",
                r.ledger_tokens
            );
            println!("relayed rows missing from the ledger:  {}", r.missing);
            if r.missing > 0 || r.outbox_tokens != r.ledger_tokens {
                std::process::exit(1);
            }
        }
    }
    Ok(())
}

/// The outbox belongs to `messages`; billing only waits for it to exist.
async fn messages_outbox_ready(client: &tokio_postgres::Client) -> anyhow::Result<()> {
    for _ in 0..30 {
        let exists: bool = client
            .query_one(
                "SELECT to_regclass($1) IS NOT NULL",
                &[&format!("{OUTBOX_SCHEMA}.usage_outbox")],
            )
            .await?
            .get(0);
        if exists {
            return Ok(());
        }
        tokio::time::sleep(Duration::from_secs(1)).await;
    }
    anyhow::bail!("{OUTBOX_SCHEMA}.usage_outbox does not exist; start the messages service first")
}
