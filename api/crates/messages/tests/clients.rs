//! The real gRPC clients against the real auth, ratelimit and safety
//! services (skipped without DATABASE_URL and REDIS_URL).

use messages::clients::{GrpcAuth, GrpcRateLimit, GrpcSafety};
use messages::deps::{AuthClient, OrgInfo, RateLimitClient, SafetyClient};
use proto::platform::{Cost, Limits};

async fn listen() -> (tokio::net::TcpListener, String) {
    let l = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let url = format!("http://{}", l.local_addr().unwrap());
    (l, url)
}

#[tokio::test]
async fn grpc_clients_against_real_services() {
    let (Some(db), Some(redis)) = (
        common::testenv::database_url(),
        common::testenv::redis_url(),
    ) else {
        return;
    };
    let limits = Limits {
        rpm: 10,
        input_tpm: 1000,
        output_tpm: 100,
    };

    let store = auth::store::AuthStore::new(
        common::db::connect(&db).await.unwrap(),
        &common::testenv::fresh_schema("t_cli"),
    );
    store.migrate().await.unwrap();
    store.create_org("acme", "Acme", limits).await.unwrap();
    let key = store.create_key("acme").await.unwrap();
    let (l, auth_url) = listen().await;
    tokio::spawn(auth::service::serve(l, store));

    let prefix = format!("{}:", common::testenv::fresh_schema("t_cli"));
    let limiter = ratelimit::redis_limiter::Limiter::new(&redis, &prefix)
        .await
        .unwrap();
    let (l, rl_url) = listen().await;
    tokio::spawn(ratelimit::service::serve(l, limiter));

    let classifier = safety::classifier::Classifier::new(vec!["badword".into()], vec![]).unwrap();
    let (l, safety_url) = listen().await;
    tokio::spawn(safety::service::serve(l, classifier));

    let auth = GrpcAuth::new(&auth_url).unwrap();
    let org = auth
        .verify(messages::app::key_hash(&key))
        .await
        .unwrap()
        .expect("known key");
    assert_eq!(
        org,
        OrgInfo {
            org_id: "acme".into(),
            limits
        }
    );
    assert_eq!(
        auth.verify(messages::app::key_hash("sk-plat-x"))
            .await
            .unwrap(),
        None
    );

    let rl = GrpcRateLimit::new(&rl_url).unwrap();
    let cost = Cost {
        requests: 1,
        input_tokens: 10,
        output_tokens: 10,
    };
    assert!(rl.reserve(&org, cost).await.unwrap().allowed);
    assert_eq!(rl.lease(&org, cost).await.unwrap(), cost);
    rl.refund(&org, cost).await;

    let safety = GrpcSafety::new(&safety_url).unwrap();
    assert_eq!(safety.classify_input("hello").await.unwrap(), None);
    assert_eq!(
        safety.classify_input("a badword").await.unwrap().as_deref(),
        Some("blocked_word")
    );
    let mut guard = safety.open_output().await.unwrap();
    assert!(guard.check("fine").await.unwrap());
    assert!(!guard.check("now badword").await.unwrap());
    assert!(guard.check("fine again").await.unwrap());
}
