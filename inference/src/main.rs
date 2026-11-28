use clap::Parser;
use inference::cli::{Args, Role};

fn main() -> anyhow::Result<()> {
    let args = Args::parse();
    match args.role {
        Role::Gateway | Role::Prefill | Role::Decode | Role::Bench => {
            println!("role {:?}: not implemented yet", args.role);
        }
    }
    Ok(())
}
