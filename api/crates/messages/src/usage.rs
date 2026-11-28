//! Usage records → the transactional outbox (`<schema>.usage_outbox`).
//! The request path only enqueues (bounded, never blocks); one writer task
//! inserts, retrying with backoff while Postgres is down. Billing relays the
//! outbox into its ledger (see the `billing` crate).

use std::sync::Arc;
use std::sync::atomic::{AtomicU64, Ordering};
use std::time::Duration;

use tokio::sync::mpsc;
use tokio_postgres::Client;

use crate::deps::{UsageRecord, UsageSink};

pub const MIGRATIONS: &[&str] = &[
    "CREATE TABLE {schema}.usage_outbox (
        id bigserial PRIMARY KEY,
        request_uuid uuid NOT NULL UNIQUE,
        org_id text NOT NULL,
        model text NOT NULL,
        input_tokens int NOT NULL,
        cached_tokens int NOT NULL,
        output_tokens int NOT NULL,
        stop_reason text NOT NULL,
        created_at timestamptz NOT NULL DEFAULT now(),
        relayed_at timestamptz)",
    "CREATE INDEX usage_outbox_pending ON {schema}.usage_outbox (id) WHERE relayed_at IS NULL",
];

pub async fn migrate(client: &Client, schema: &str) -> anyhow::Result<()> {
    common::db::migrate(client, schema, MIGRATIONS).await
}

pub struct PgUsageSink {
    tx: mpsc::Sender<UsageRecord>,
    dropped: Arc<AtomicU64>,
}

impl PgUsageSink {
    /// Starts the writer task; `capacity` bounds the in-memory queue.
    pub fn start(client: Client, schema: &str, capacity: usize) -> Self {
        let (tx, rx) = mpsc::channel(capacity);
        tokio::spawn(write_loop(client, format!(
            "INSERT INTO {schema}.usage_outbox
               (request_uuid, org_id, model, input_tokens, cached_tokens, output_tokens, stop_reason)
             VALUES ($1, $2, $3, $4, $5, $6, $7)
             ON CONFLICT (request_uuid) DO NOTHING"
        ), rx));
        Self {
            tx,
            dropped: Arc::new(AtomicU64::new(0)),
        }
    }

    /// Records lost because the queue was full (reconciliation shows the gap).
    pub fn dropped(&self) -> u64 {
        self.dropped.load(Ordering::Relaxed)
    }
}

impl UsageSink for PgUsageSink {
    fn record(&self, usage: UsageRecord) {
        if let Err(e) = self.tx.try_send(usage) {
            self.dropped.fetch_add(1, Ordering::Relaxed);
            eprintln!("messages: usage queue full or closed, dropping a record: {e}");
        }
    }
}

async fn write_loop(client: Client, sql: String, mut rx: mpsc::Receiver<UsageRecord>) {
    while let Some(u) = rx.recv().await {
        let mut backoff = Duration::from_millis(100);
        loop {
            let res = client
                .execute(
                    &sql,
                    &[
                        &u.request_uuid,
                        &u.org_id,
                        &u.model,
                        &(u.input_tokens as i32),
                        &(u.cached_tokens as i32),
                        &(u.output_tokens as i32),
                        &u.stop_reason,
                    ],
                )
                .await;
            match res {
                Ok(_) => break,
                Err(e) => {
                    // ponytail: one connection, retried forever; reconnecting is the upgrade if the connection itself dies
                    eprintln!("messages: outbox insert failed, retrying in {backoff:?}: {e}");
                    tokio::time::sleep(backoff).await;
                    backoff = (backoff * 2).min(Duration::from_secs(5));
                }
            }
        }
    }
}
