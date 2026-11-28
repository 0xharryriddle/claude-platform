//! Safety over real gRPC sockets.

use std::time::Duration;

use proto::platform::{ClassifyInputRequest, OutputWindow, safety_client::SafetyClient};
use safety::classifier::Classifier;
use tonic::transport::Channel;

async fn client() -> SafetyClient<Channel> {
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    let c = Classifier::new(vec!["badword".into()], vec![]).unwrap();
    tokio::spawn(safety::service::serve(listener, c));
    SafetyClient::connect(format!("http://{addr}"))
        .await
        .unwrap()
}

#[tokio::test]
async fn classify_input_unary() {
    let mut c = client().await;
    let ok = c
        .classify_input(ClassifyInputRequest {
            request_id: "r".into(),
            text: "hello".into(),
        })
        .await
        .unwrap()
        .into_inner();
    assert!(ok.allowed);
    let bad = c
        .classify_input(ClassifyInputRequest {
            request_id: "r".into(),
            text: "a badword".into(),
        })
        .await
        .unwrap()
        .into_inner();
    assert!(!bad.allowed);
    assert_eq!(bad.category, "blocked_word");
}

#[tokio::test]
async fn bidi_verdicts_keep_seq_order() {
    let mut c = client().await;
    let (tx, rx) = tokio::sync::mpsc::channel(8);
    let mut verdicts = c
        .classify_output(tokio_stream::wrappers::ReceiverStream::new(rx))
        .await
        .unwrap()
        .into_inner();
    let mut got = Vec::new();
    for seq in 1..=5u64 {
        let text = if seq == 4 {
            "now a badword"
        } else {
            "fine text"
        };
        tx.send(OutputWindow {
            seq,
            text: text.into(),
        })
        .await
        .unwrap();
        let v = verdicts.message().await.unwrap().unwrap();
        got.push((v.seq, v.allowed));
    }
    assert_eq!(
        got,
        vec![(1, true), (2, true), (3, true), (4, false), (5, true)]
    );
}

#[tokio::test]
async fn client_close_ends_server_stream() {
    let mut c = client().await;
    let (tx, rx) = tokio::sync::mpsc::channel(8);
    let mut verdicts = c
        .classify_output(tokio_stream::wrappers::ReceiverStream::new(rx))
        .await
        .unwrap()
        .into_inner();
    tx.send(OutputWindow {
        seq: 1,
        text: "x".into(),
    })
    .await
    .unwrap();
    assert!(verdicts.message().await.unwrap().is_some());
    drop(tx);
    let end = tokio::time::timeout(Duration::from_secs(2), verdicts.message())
        .await
        .expect("stream should end");
    assert!(end.unwrap().is_none());
}
