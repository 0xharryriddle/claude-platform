//! Opt-in infrastructure for tests: set `DATABASE_URL` / `REDIS_URL`
//! (or run `scripts/test-infra.sh`) to enable them.

use std::sync::atomic::{AtomicU32, Ordering};
use std::time::{SystemTime, UNIX_EPOCH};

pub fn database_url() -> Option<String> {
    var("DATABASE_URL")
}

pub fn redis_url() -> Option<String> {
    var("REDIS_URL")
}

fn var(name: &str) -> Option<String> {
    let v = std::env::var(name).ok().filter(|v| !v.is_empty());
    if v.is_none() {
        eprintln!("skipped: {name} not set");
    }
    v
}

/// A schema / key-prefix name unique to this test run, so tests never share state.
pub fn fresh_schema(prefix: &str) -> String {
    static N: AtomicU32 = AtomicU32::new(0);
    let nanos = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map_or(0, |d| d.as_nanos());
    format!(
        "{prefix}_{}_{}_{}",
        std::process::id(),
        nanos % 1_000_000_000,
        N.fetch_add(1, Ordering::Relaxed)
    )
}
