//! Auth against real Postgres (skipped without DATABASE_URL).

use auth::keys;
use auth::service;
use auth::store::AuthStore;
use common::testenv;
use proto::platform::{Limits, VerifyKeyRequest, auth_client::AuthClient};
use tonic::Code;

const LIMITS: Limits = Limits {
    rpm: 60,
    input_tpm: 1000,
    output_tpm: 500,
};

async fn store() -> Option<AuthStore> {
    let url = testenv::database_url()?;
    let client = common::db::connect(&url).await.unwrap();
    let store = AuthStore::new(client, &testenv::fresh_schema("t_auth"));
    store.migrate().await.unwrap();
    store.create_org("acme", "Acme", LIMITS).await.unwrap();
    Some(store)
}

#[tokio::test]
async fn verify_known_key() {
    let Some(s) = store().await else { return };
    let key = s.create_key("acme").await.unwrap();
    let got = s.verify(&keys::hash(&key)).await.unwrap();
    assert_eq!(got, Some(("acme".to_string(), LIMITS)));
}

#[tokio::test]
async fn unknown_and_revoked_keys_fail() {
    let Some(s) = store().await else { return };
    assert_eq!(s.verify(&keys::hash("sk-plat-nope")).await.unwrap(), None);
    let key = s.create_key("acme").await.unwrap();
    assert!(s.revoke(&key).await.unwrap());
    assert_eq!(s.verify(&keys::hash(&key)).await.unwrap(), None);
    assert!(!s.revoke(&key).await.unwrap(), "second revoke is a no-op");
}

#[tokio::test]
async fn create_org_updates_limits() {
    let Some(s) = store().await else { return };
    let higher = Limits { rpm: 120, ..LIMITS };
    s.create_org("acme", "Acme", higher).await.unwrap();
    let key = s.create_key("acme").await.unwrap();
    assert_eq!(
        s.verify(&keys::hash(&key)).await.unwrap().unwrap().1,
        higher
    );
}

async fn client_for(s: AuthStore) -> AuthClient<tonic::transport::Channel> {
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    tokio::spawn(service::serve(listener, s));
    AuthClient::connect(format!("http://{addr}")).await.unwrap()
}

#[tokio::test]
async fn grpc_verify_round_trip() {
    let Some(s) = store().await else { return };
    let key = s.create_key("acme").await.unwrap();
    let mut c = client_for(s).await;
    let ok = c
        .verify_key(VerifyKeyRequest {
            key_sha256: keys::hash(&key).to_vec(),
        })
        .await
        .unwrap()
        .into_inner();
    assert!(ok.valid);
    assert_eq!(ok.org_id, "acme");
    assert_eq!(ok.limits, Some(LIMITS));
    let bad = c
        .verify_key(VerifyKeyRequest {
            key_sha256: keys::hash("x").to_vec(),
        })
        .await
        .unwrap()
        .into_inner();
    assert!(!bad.valid);
}

#[tokio::test]
async fn grpc_rejects_bad_hash_length() {
    let Some(s) = store().await else { return };
    let mut c = client_for(s).await;
    let err = c
        .verify_key(VerifyKeyRequest {
            key_sha256: vec![1, 2, 3],
        })
        .await
        .unwrap_err();
    assert_eq!(err.code(), Code::InvalidArgument);
}
