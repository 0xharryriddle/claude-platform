use auth::store::AuthStore;
use clap::{Parser, Subcommand};
use proto::platform::Limits;

const SCHEMA: &str = "auth";

/// Messages API Layer — auth service.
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
    /// Serve VerifyKey over gRPC.
    Serve {
        #[arg(long, default_value = "127.0.0.1:8101")]
        listen: String,
    },
    /// Create an org, or update its limits.
    CreateOrg {
        #[arg(long)]
        id: String,
        #[arg(long)]
        name: String,
        #[arg(long, default_value_t = 60)]
        rpm: u32,
        #[arg(long, default_value_t = 100_000)]
        input_tpm: u32,
        #[arg(long, default_value_t = 20_000)]
        output_tpm: u32,
    },
    /// Create a key for an org and print it once.
    CreateKey {
        #[arg(long)]
        org: String,
    },
    /// Revoke a key.
    RevokeKey {
        #[arg(long)]
        key: String,
    },
}

#[tokio::main]
async fn main() -> anyhow::Result<()> {
    let cli = Cli::parse();
    let store = AuthStore::new(common::db::connect(&cli.database_url).await?, SCHEMA);
    store.migrate().await?;
    match cli.cmd {
        Cmd::Serve { listen } => {
            let listener = tokio::net::TcpListener::bind(&listen).await?;
            eprintln!("auth listening on {}", listener.local_addr()?);
            auth::service::serve(listener, store).await?;
        }
        Cmd::CreateOrg {
            id,
            name,
            rpm,
            input_tpm,
            output_tpm,
        } => {
            store
                .create_org(
                    &id,
                    &name,
                    Limits {
                        rpm,
                        input_tpm,
                        output_tpm,
                    },
                )
                .await?;
            eprintln!("org {id} ready");
        }
        Cmd::CreateKey { org } => println!("{}", store.create_key(&org).await?),
        Cmd::RevokeKey { key } => {
            let revoked = store.revoke(&key).await?;
            eprintln!(
                "{}",
                if revoked {
                    "revoked"
                } else {
                    "no active key matched"
                }
            );
        }
    }
    Ok(())
}
