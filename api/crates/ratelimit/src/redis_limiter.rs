//! The token buckets in Redis, driven by one atomic Lua script.

use proto::platform::{Cost, Limits};
use redis::Script;
use redis::aio::MultiplexedConnection;

use crate::Decision;

pub struct Limiter {
    conn: MultiplexedConnection,
    script: Script,
    prefix: String,
}

impl Limiter {
    pub async fn new(redis_url: &str, key_prefix: &str) -> anyhow::Result<Self> {
        let conn = redis::Client::open(redis_url)?
            .get_multiplexed_async_connection()
            .await?;
        Ok(Self {
            conn,
            script: Script::new(include_str!("reserve.lua")),
            prefix: key_prefix.to_string(),
        })
    }

    pub async fn reserve(
        &self,
        org: &str,
        limits: &Limits,
        cost: &Cost,
    ) -> anyhow::Result<Decision> {
        let [ok, wait] = self.run(org, limits, cost, "reserve").await?;
        Ok(Decision {
            allowed: ok == 1,
            retry_after_ms: wait as u32,
        })
    }

    pub async fn refund(&self, org: &str, limits: &Limits, cost: &Cost) -> anyhow::Result<()> {
        self.run(org, limits, cost, "refund").await.map(|_| ())
    }

    /// Reserves `want` in advance for a caller's local tier; grants all or nothing.
    pub async fn lease(&self, org: &str, limits: &Limits, want: &Cost) -> anyhow::Result<Cost> {
        let granted = self.reserve(org, limits, want).await?.allowed;
        Ok(if granted { *want } else { Cost::default() })
    }

    async fn run(
        &self,
        org: &str,
        limits: &Limits,
        cost: &Cost,
        mode: &str,
    ) -> anyhow::Result<[i64; 2]> {
        let p = &self.prefix;
        let reply: Vec<i64> = self
            .script
            .key(format!("{p}{org}:rpm"))
            .key(format!("{p}{org}:itpm"))
            .key(format!("{p}{org}:otpm"))
            .arg(limits.rpm)
            .arg(limits.input_tpm)
            .arg(limits.output_tpm)
            .arg(cost.requests)
            .arg(cost.input_tokens)
            .arg(cost.output_tokens)
            .arg(mode)
            .invoke_async(&mut self.conn.clone())
            .await?;
        match reply[..] {
            [a, b] => Ok([a, b]),
            _ => anyhow::bail!("unexpected script reply {reply:?}"),
        }
    }
}
