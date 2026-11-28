//! The Lua script against real Redis (skipped without REDIS_URL).

use std::sync::Arc;

use common::testenv;
use proto::platform::{
    Cost, LeaseRequest, Limits, ReserveRequest, rate_limit_client::RateLimitClient,
};
use ratelimit::bucket::{self, BucketState};
use ratelimit::redis_limiter::Limiter;

const LIMITS: Limits = Limits {
    rpm: 10,
    input_tpm: 1000,
    output_tpm: 100,
};

fn cost(r: u32, i: u32, o: u32) -> Cost {
    Cost {
        requests: r,
        input_tokens: i,
        output_tokens: o,
    }
}

async fn limiter() -> Option<Limiter> {
    let url = testenv::redis_url()?;
    let prefix = format!("{}:", testenv::fresh_schema("t_rl"));
    Some(Limiter::new(&url, &prefix).await.unwrap())
}

#[tokio::test]
async fn lua_matches_model() {
    let Some(l) = limiter().await else { return };
    let caps = [10.0, 1000.0, 100.0];
    let mut model = caps.map(|c| BucketState {
        tokens: c,
        ts_ms: 0,
    });
    let steps = [
        (cost(3, 100, 30), true),
        (cost(3, 100, 30), true),
        (cost(3, 100, 30), true),
        (cost(3, 100, 30), false),
        (cost(0, 0, 0), false),
    ];
    for (i, (c, reserve)) in steps.into_iter().enumerate() {
        let need = [
            c.requests as f64,
            c.input_tokens as f64,
            c.output_tokens as f64,
        ];
        if reserve {
            let want = bucket::check(model, caps, need, 0);
            let got = l.reserve("acme", &LIMITS, &c).await.unwrap();
            assert_eq!(got.allowed, want.is_ok(), "step {i}");
            if let Ok(s) = want {
                model = s;
            }
        } else {
            let back = cost(3, 100, 30);
            l.refund("acme", &LIMITS, &back).await.unwrap();
            model = bucket::refund(model, caps, [3.0, 100.0, 30.0], 0);
        }
    }
    // after the refund, one more reservation fits in both
    assert!(bucket::check(model, caps, [3.0, 100.0, 30.0], 0).is_ok());
    assert!(
        l.reserve("acme", &LIMITS, &cost(3, 100, 30))
            .await
            .unwrap()
            .allowed
    );
}

#[tokio::test]
async fn denial_reports_wait_and_debits_nothing() {
    let Some(l) = limiter().await else { return };
    let d = l.reserve("acme", &LIMITS, &cost(1, 1, 101)).await.unwrap();
    assert!(!d.allowed);
    assert_eq!(d.retry_after_ms, bucket::NEVER_FITS_MS as u32);
    // the denied call must not have taken the request slot: 10 more fit
    for _ in 0..10 {
        assert!(
            l.reserve("acme", &LIMITS, &cost(1, 0, 0))
                .await
                .unwrap()
                .allowed
        );
    }
    let d = l.reserve("acme", &LIMITS, &cost(1, 0, 0)).await.unwrap();
    assert!(!d.allowed && d.retry_after_ms > 0 && d.retry_after_ms <= 6_000);
}

#[tokio::test]
async fn atomic_under_concurrency() {
    let Some(l) = limiter().await else { return };
    let l = Arc::new(l);
    let tasks = (0..100).map(|_| {
        let l = l.clone();
        tokio::spawn(async move {
            l.reserve("acme", &LIMITS, &cost(1, 0, 0))
                .await
                .unwrap()
                .allowed
        })
    });
    let allowed = futures::future::join_all(tasks)
        .await
        .into_iter()
        .filter(|r| *r.as_ref().unwrap())
        .count();
    assert_eq!(allowed, 10);
}

#[tokio::test]
async fn lease_grants_all_or_nothing() {
    let Some(l) = limiter().await else { return };
    assert_eq!(
        l.lease("acme", &LIMITS, &cost(5, 0, 0)).await.unwrap(),
        cost(5, 0, 0)
    );
    assert_eq!(
        l.lease("acme", &LIMITS, &cost(6, 0, 0)).await.unwrap(),
        cost(0, 0, 0)
    );
}

#[tokio::test]
async fn grpc_round_trip() {
    let Some(l) = limiter().await else { return };
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    tokio::spawn(ratelimit::service::serve(listener, l));
    let mut c = RateLimitClient::connect(format!("http://{addr}"))
        .await
        .unwrap();
    let r = c
        .reserve(ReserveRequest {
            org_id: "acme".into(),
            limits: Some(LIMITS),
            cost: Some(cost(1, 10, 10)),
        })
        .await
        .unwrap()
        .into_inner();
    assert!(r.allowed);
    let lease = c
        .lease(LeaseRequest {
            org_id: "acme".into(),
            limits: Some(LIMITS),
            want: Some(cost(2, 0, 0)),
        })
        .await
        .unwrap()
        .into_inner();
    assert_eq!(lease.granted, Some(cost(2, 0, 0)));
    assert_eq!(lease.ttl_ms, 1000);
    let err = c
        .reserve(ReserveRequest {
            org_id: "acme".into(),
            limits: None,
            cost: None,
        })
        .await
        .unwrap_err();
    assert_eq!(err.code(), tonic::Code::InvalidArgument);
}
