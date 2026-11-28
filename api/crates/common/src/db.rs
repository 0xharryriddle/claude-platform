//! Postgres connection and a minimal migration runner.

use tokio_postgres::Client;

/// Connects and drives the connection on a background task.
pub async fn connect(url: &str) -> anyhow::Result<Client> {
    let (client, conn) = tokio_postgres::connect(url, tokio_postgres::NoTls)
        .await
        .map_err(|e| anyhow::anyhow!("connect to postgres: {e}"))?;
    tokio::spawn(async move {
        if let Err(e) = conn.await {
            eprintln!("postgres connection closed: {e}");
        }
    });
    Ok(client)
}

/// Applies `steps` in order inside `schema`; `{schema}` in a step is replaced
/// by the schema name. Applied steps are recorded and skipped next time.
pub async fn migrate(client: &Client, schema: &str, steps: &[&str]) -> anyhow::Result<()> {
    anyhow::ensure!(valid_ident(schema), "invalid schema name {schema:?}");
    client
        .batch_execute(&format!(
            "CREATE SCHEMA IF NOT EXISTS {schema};
             CREATE TABLE IF NOT EXISTS {schema}.migrations (version int PRIMARY KEY)"
        ))
        .await?;
    for (version, step) in steps.iter().enumerate() {
        let version = version as i32;
        let applied = client
            .query_opt(
                &format!("SELECT 1 FROM {schema}.migrations WHERE version = $1"),
                &[&version],
            )
            .await?
            .is_some();
        if applied {
            continue;
        }
        let sql = step.replace("{schema}", schema);
        let tx =
            format!("BEGIN; {sql}; INSERT INTO {schema}.migrations VALUES ({version}); COMMIT;");
        if let Err(e) = client.batch_execute(&tx).await {
            let _ = client.batch_execute("ROLLBACK").await;
            anyhow::bail!("migration {schema}#{version} failed: {e}");
        }
    }
    Ok(())
}

/// Schema names are interpolated into SQL, so only `[a-z0-9_]` is accepted.
pub(crate) fn valid_ident(s: &str) -> bool {
    !s.is_empty()
        && s.bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'_')
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::testenv;

    #[tokio::test]
    async fn migrate_is_idempotent() {
        let Some(url) = testenv::database_url() else {
            return;
        };
        let client = connect(&url).await.unwrap();
        let schema = testenv::fresh_schema("t_migrate");
        let steps = [
            "CREATE TABLE {schema}.items (id int PRIMARY KEY)",
            "INSERT INTO {schema}.items VALUES (1)",
        ];
        migrate(&client, &schema, &steps).await.unwrap();
        migrate(&client, &schema, &steps).await.unwrap();
        let n: i64 = client
            .query_one(&format!("SELECT count(*) FROM {schema}.items"), &[])
            .await
            .unwrap()
            .get(0);
        assert_eq!(n, 1);
        let versions: Vec<i32> = client
            .query(
                &format!("SELECT version FROM {schema}.migrations ORDER BY version"),
                &[],
            )
            .await
            .unwrap()
            .iter()
            .map(|r| r.get(0))
            .collect();
        assert_eq!(versions, vec![0, 1]);
    }

    #[test]
    fn rejects_unsafe_schema_names() {
        assert!(valid_ident("auth_1"));
        assert!(!valid_ident("auth; DROP TABLE x"));
        assert!(!valid_ident(""));
    }
}
