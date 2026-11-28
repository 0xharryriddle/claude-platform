//! Outbox → ledger, one transaction per batch. `FOR UPDATE SKIP LOCKED`
//! lets several relays share the work without waiting on each other;
//! `ON CONFLICT DO NOTHING` makes a replayed row harmless.

use tokio_postgres::Client;

/// Micro-USD per token. `input` applies to uncached prompt tokens.
#[derive(Debug, Clone, Copy)]
pub struct Prices {
    pub input: i64,
    pub cached: i64,
    pub output: i64,
}

pub const LEDGER_MIGRATIONS: &[&str] = &["CREATE TABLE {schema}.ledger (
    request_uuid uuid PRIMARY KEY,
    org_id text NOT NULL,
    input_tokens int NOT NULL,
    cached_tokens int NOT NULL,
    output_tokens int NOT NULL,
    amount_microusd bigint NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now())"];

pub async fn migrate_ledger(client: &Client, schema: &str) -> anyhow::Result<()> {
    common::db::migrate(client, schema, LEDGER_MIGRATIONS).await
}

pub fn amount(p: Prices, input: i64, cached: i64, output: i64) -> i64 {
    p.input * (input - cached).max(0) + p.cached * cached + p.output * output
}

/// Relays up to `batch` pending rows; returns how many it relayed.
pub async fn relay_once(
    client: &mut Client,
    outbox: &str,
    ledger: &str,
    prices: Prices,
    batch: i64,
) -> anyhow::Result<usize> {
    let tx = client.transaction().await?;
    let rows = tx
        .query(
            &format!(
                "SELECT id, request_uuid, org_id, input_tokens, cached_tokens, output_tokens
                 FROM {outbox}.usage_outbox WHERE relayed_at IS NULL
                 ORDER BY id LIMIT $1 FOR UPDATE SKIP LOCKED"
            ),
            &[&batch],
        )
        .await?;
    let insert = format!(
        "INSERT INTO {ledger}.ledger (request_uuid, org_id, input_tokens, cached_tokens, output_tokens, amount_microusd)
         VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT (request_uuid) DO NOTHING"
    );
    let mut ids = Vec::with_capacity(rows.len());
    for r in &rows {
        let (input, cached, output): (i32, i32, i32) = (r.get(3), r.get(4), r.get(5));
        let amount = amount(prices, input as i64, cached as i64, output as i64);
        let uuid: uuid::Uuid = r.get(1);
        let org: String = r.get(2);
        tx.execute(&insert, &[&uuid, &org, &input, &cached, &output, &amount])
            .await?;
        ids.push(r.get::<_, i64>(0));
    }
    tx.execute(
        &format!("UPDATE {outbox}.usage_outbox SET relayed_at = now() WHERE id = ANY($1)"),
        &[&ids],
    )
    .await?;
    tx.commit().await?;
    Ok(rows.len())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn prices_uncached_cached_and_output_separately() {
        let p = Prices {
            input: 3,
            cached: 1,
            output: 15,
        };
        assert_eq!(amount(p, 100, 40, 2), 60 * 3 + 40 + 30);
        assert_eq!(
            amount(p, 10, 20, 0),
            20,
            "cached never exceeds input in the price"
        );
    }
}
