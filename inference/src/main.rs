use clap::Parser;
use inference::cli::{Args, Role};

#[tokio::main]
async fn main() -> anyhow::Result<()> {
    let args = Args::parse();
    match args.role {
        // A prefill node is the same service; it just receives Prefill calls.
        Role::Decode | Role::Prefill => {
            let (addr, task) = inference::node::spawn_node(&args).await?;
            eprintln!("{:?} node listening on {addr}", args.role);
            task.await?;
        }
        Role::Gateway | Role::Bench => {
            anyhow::bail!("role {:?}: not implemented yet", args.role);
        }
    }
    Ok(())
}
