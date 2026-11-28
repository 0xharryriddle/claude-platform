//! The usage outbox writer against real Postgres (skipped without DATABASE_URL).

use std::time::Duration;

use common::testenv;
use messages::deps::{UsageRecord, UsageSink};
use messages::usage::{PgUsageSink, migrate};

fn record(uuid: uuid::Uuid, out: u32) -> UsageRecord {
    UsageRecord {
        request_uuid: uuid,
        org_id: "acme".into(),
        model: "m".into(),
        input_tokens: 100,
        cached_tokens: 32,
        output_tokens: out,
        stop_reason: "end_turn".into(),
    }
}

async fn rows(url: &str, schema: &str) -> Vec<(uuid::Uuid, i32)> {
    let c = common::db::connect(url).await.unwrap();
    c.query(
        &format!("SELECT request_uuid, output_tokens FROM {schema}.usage_outbox ORDER BY id"),
        &[],
    )
    .await
    .unwrap()
    .iter()
    .map(|r| (r.get(0), r.get(1)))
    .collect()
}

async fn eventually_rows(url: &str, schema: &str, n: usize) -> Vec<(uuid::Uuid, i32)> {
    for _ in 0..200 {
        let r = rows(url, schema).await;
        if r.len() >= n {
            return r;
        }
        tokio::time::sleep(Duration::from_millis(10)).await;
    }
    panic!("outbox never reached {n} rows");
}

#[tokio::test]
async fn sink_writes_outbox() {
    let Some(url) = testenv::database_url() else {
        return;
    };
    let schema = testenv::fresh_schema("t_outbox");
    let client = common::db::connect(&url).await.unwrap();
    migrate(&client, &schema).await.unwrap();
    let sink = PgUsageSink::start(client, &schema, 100);
    let id = uuid::Uuid::new_v4();
    sink.record(record(id, 7));
    assert_eq!(eventually_rows(&url, &schema, 1).await, vec![(id, 7)]);
}

#[tokio::test]
async fn sink_is_idempotent_on_uuid() {
    let Some(url) = testenv::database_url() else {
        return;
    };
    let schema = testenv::fresh_schema("t_outbox");
    let client = common::db::connect(&url).await.unwrap();
    migrate(&client, &schema).await.unwrap();
    let sink = PgUsageSink::start(client, &schema, 100);
    let id = uuid::Uuid::new_v4();
    sink.record(record(id, 7));
    sink.record(record(id, 9));
    sink.record(record(uuid::Uuid::new_v4(), 1)); // a marker that both were processed
    let r = eventually_rows(&url, &schema, 2).await;
    assert_eq!(r.len(), 2);
    assert_eq!(r[0], (id, 7), "the first write wins");
}

#[tokio::test]
async fn full_queue_drops_and_counts() {
    let Some(url) = testenv::database_url() else {
        return;
    };
    let schema = testenv::fresh_schema("t_outbox");
    let client = common::db::connect(&url).await.unwrap();
    migrate(&client, &schema).await.unwrap();
    let sink = PgUsageSink::start(client, &schema, 1);
    for _ in 0..50 {
        sink.record(record(uuid::Uuid::new_v4(), 1));
    }
    assert!(
        sink.dropped() > 0,
        "a bounded queue sheds instead of growing"
    );
}
