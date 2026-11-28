//! Orgs and API keys in Postgres.

use proto::platform::Limits;
use tokio_postgres::Client;

use crate::keys;

const MIGRATIONS: &[&str] = &[
    "CREATE TABLE {schema}.orgs (
        id text PRIMARY KEY,
        name text NOT NULL,
        rpm int NOT NULL,
        input_tpm int NOT NULL,
        output_tpm int NOT NULL)",
    "CREATE TABLE {schema}.api_keys (
        hash bytea PRIMARY KEY,
        org_id text NOT NULL REFERENCES {schema}.orgs(id),
        created_at timestamptz NOT NULL DEFAULT now(),
        revoked_at timestamptz)",
];

pub struct AuthStore {
    client: Client,
    schema: String,
}

impl AuthStore {
    pub fn new(client: Client, schema: &str) -> Self {
        Self {
            client,
            schema: schema.to_string(),
        }
    }

    pub async fn migrate(&self) -> anyhow::Result<()> {
        common::db::migrate(&self.client, &self.schema, MIGRATIONS).await
    }

    /// Creates the org, or updates its name and limits if it exists.
    pub async fn create_org(&self, id: &str, name: &str, limits: Limits) -> anyhow::Result<()> {
        let s = &self.schema;
        self.client
            .execute(
                &format!(
                    "INSERT INTO {s}.orgs (id, name, rpm, input_tpm, output_tpm) VALUES ($1, $2, $3, $4, $5)
                     ON CONFLICT (id) DO UPDATE SET name = $2, rpm = $3, input_tpm = $4, output_tpm = $5"
                ),
                &[&id, &name, &(limits.rpm as i32), &(limits.input_tpm as i32), &(limits.output_tpm as i32)],
            )
            .await?;
        Ok(())
    }

    /// Returns the new key; it is never stored and cannot be shown again.
    pub async fn create_key(&self, org_id: &str) -> anyhow::Result<String> {
        let key = keys::generate();
        let s = &self.schema;
        self.client
            .execute(
                &format!("INSERT INTO {s}.api_keys (hash, org_id) VALUES ($1, $2)"),
                &[&keys::hash(&key).as_slice(), &org_id],
            )
            .await?;
        Ok(key)
    }

    /// True if an active key was revoked.
    pub async fn revoke(&self, key: &str) -> anyhow::Result<bool> {
        let s = &self.schema;
        let n = self
            .client
            .execute(
                &format!("UPDATE {s}.api_keys SET revoked_at = now() WHERE hash = $1 AND revoked_at IS NULL"),
                &[&keys::hash(key).as_slice()],
            )
            .await?;
        Ok(n == 1)
    }

    /// The org and limits of an active key, `None` if unknown or revoked.
    pub async fn verify(&self, hash: &[u8; 32]) -> anyhow::Result<Option<(String, Limits)>> {
        let s = &self.schema;
        let row = self
            .client
            .query_opt(
                &format!(
                    "SELECT o.id, o.rpm, o.input_tpm, o.output_tpm FROM {s}.api_keys k
                     JOIN {s}.orgs o ON o.id = k.org_id
                     WHERE k.hash = $1 AND k.revoked_at IS NULL"
                ),
                &[&hash.as_slice()],
            )
            .await?;
        Ok(row.map(|r| {
            let limit = |i: usize| r.get::<_, i32>(i) as u32;
            (
                r.get(0),
                Limits {
                    rpm: limit(1),
                    input_tpm: limit(2),
                    output_tpm: limit(3),
                },
            )
        }))
    }
}
