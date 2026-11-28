//! Compares relayed outbox rows with the ledger.

use tokio_postgres::Client;

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Report {
    /// Sums of input, cached and output tokens.
    pub outbox_tokens: [i64; 3],
    pub ledger_tokens: [i64; 3],
    /// Relayed outbox rows with no ledger entry.
    pub missing: i64,
}

pub async fn reconcile(client: &Client, outbox: &str, ledger: &str) -> anyhow::Result<Report> {
    let sums = |table: String, filter: &str| {
        format!(
            "SELECT coalesce(sum(input_tokens), 0)::bigint, coalesce(sum(cached_tokens), 0)::bigint,
                    coalesce(sum(output_tokens), 0)::bigint FROM {table} {filter}"
        )
    };
    let o = client
        .query_one(
            &sums(
                format!("{outbox}.usage_outbox"),
                "WHERE relayed_at IS NOT NULL",
            ),
            &[],
        )
        .await?;
    let l = client
        .query_one(&sums(format!("{ledger}.ledger"), ""), &[])
        .await?;
    let missing: i64 = client
        .query_one(
            &format!(
                "SELECT count(*) FROM {outbox}.usage_outbox o WHERE o.relayed_at IS NOT NULL
                 AND NOT EXISTS (SELECT 1 FROM {ledger}.ledger l WHERE l.request_uuid = o.request_uuid)"
            ),
            &[],
        )
        .await?
        .get(0);
    let three = |r: &tokio_postgres::Row| [r.get(0), r.get(1), r.get(2)];
    Ok(Report {
        outbox_tokens: three(&o),
        ledger_tokens: three(&l),
        missing,
    })
}
