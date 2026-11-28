//! Relay and reconciliation against real Postgres (skipped without DATABASE_URL).

use billing::reconcile::reconcile;
use billing::relay::{Prices, migrate_ledger, relay_once};
use common::testenv;

const PRICES: Prices = Prices {
    input: 3,
    cached: 1,
    output: 15,
};

struct Db {
    url: String,
    outbox: String,
    ledger: String,
}

async fn setup(rows: usize) -> Option<Db> {
    let url = testenv::database_url()?;
    let (outbox, ledger) = (
        testenv::fresh_schema("t_box"),
        testenv::fresh_schema("t_led"),
    );
    let c = common::db::connect(&url).await.unwrap();
    messages::usage::migrate(&c, &outbox).await.unwrap();
    migrate_ledger(&c, &ledger).await.unwrap();
    for i in 0..rows {
        c.execute(
            &format!(
                "INSERT INTO {outbox}.usage_outbox (request_uuid, org_id, model, input_tokens, cached_tokens, output_tokens, stop_reason)
                 VALUES ($1, 'acme', 'm', 100, 40, $2, 'end_turn')"
            ),
            &[&uuid::Uuid::new_v4(), &(i as i32 + 1)],
        )
        .await
        .unwrap();
    }
    Some(Db {
        url,
        outbox,
        ledger,
    })
}

async fn count(db: &Db, sql: &str) -> i64 {
    let c = common::db::connect(&db.url).await.unwrap();
    c.query_one(
        &sql.replace("{o}", &db.outbox).replace("{l}", &db.ledger),
        &[],
    )
    .await
    .unwrap()
    .get(0)
}

async fn drain(db: &Db) -> usize {
    let mut c = common::db::connect(&db.url).await.unwrap();
    let mut total = 0;
    loop {
        let n = relay_once(&mut c, &db.outbox, &db.ledger, PRICES, 100)
            .await
            .unwrap();
        if n == 0 {
            return total;
        }
        total += n;
    }
}

#[tokio::test]
async fn relay_moves_rows_and_prices_them() {
    let Some(db) = setup(3).await else { return };
    assert_eq!(drain(&db).await, 3);
    assert_eq!(count(&db, "SELECT count(*) FROM {l}.ledger").await, 3);
    assert_eq!(
        count(
            &db,
            "SELECT count(*) FROM {o}.usage_outbox WHERE relayed_at IS NULL"
        )
        .await,
        0
    );
    // (100 - 40) * 3 + 40 * 1 + out * 15, for out = 1, 2, 3
    let total = count(&db, "SELECT sum(amount_microusd)::bigint FROM {l}.ledger").await;
    assert_eq!(total, 3 * (60 * 3 + 40) + (1 + 2 + 3) * 15);
}

#[tokio::test]
async fn concurrent_relays_never_double_bill() {
    let Some(db) = setup(500).await else { return };
    let (a, b) = tokio::join!(drain(&db), drain(&db));
    assert_eq!(
        a + b,
        500,
        "every row relayed exactly once across both relays"
    );
    assert!(
        a > 0 && b > 0,
        "both relays did work (SKIP LOCKED let them share)"
    );
    assert_eq!(count(&db, "SELECT count(*) FROM {l}.ledger").await, 500);
}

#[tokio::test]
async fn replayed_row_is_ignored() {
    let Some(db) = setup(2).await else { return };
    drain(&db).await;
    let before = count(&db, "SELECT sum(amount_microusd)::bigint FROM {l}.ledger").await;
    let c = common::db::connect(&db.url).await.unwrap();
    c.execute(&format!("UPDATE {}.usage_outbox SET relayed_at = NULL WHERE id = (SELECT min(id) FROM {}.usage_outbox)", db.outbox, db.outbox), &[])
        .await
        .unwrap();
    assert_eq!(drain(&db).await, 1, "the row is relayed again");
    assert_eq!(count(&db, "SELECT count(*) FROM {l}.ledger").await, 2);
    assert_eq!(
        count(&db, "SELECT sum(amount_microusd)::bigint FROM {l}.ledger").await,
        before,
        "but billed once"
    );
}

#[tokio::test]
async fn reconcile_reports_gap() {
    let Some(db) = setup(4).await else { return };
    drain(&db).await;
    let c = common::db::connect(&db.url).await.unwrap();
    let clean = reconcile(&c, &db.outbox, &db.ledger).await.unwrap();
    assert_eq!(clean.missing, 0);
    assert_eq!(clean.outbox_tokens, clean.ledger_tokens);
    assert_eq!(clean.outbox_tokens, [400, 160, 10]);
    c.execute(&format!("DELETE FROM {}.ledger WHERE request_uuid = (SELECT request_uuid FROM {}.ledger LIMIT 1)", db.ledger, db.ledger), &[])
        .await
        .unwrap();
    let gap = reconcile(&c, &db.outbox, &db.ledger).await.unwrap();
    assert_eq!(gap.missing, 1);
    assert_ne!(gap.outbox_tokens, gap.ledger_tokens);
}
