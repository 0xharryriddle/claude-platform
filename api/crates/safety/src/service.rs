//! gRPC front: unary input classification and a bidirectional stream for
//! output windows (one verdict per window, same `seq`, in order).

use std::pin::Pin;
use std::sync::Arc;

use proto::platform::safety_server::{Safety, SafetyServer};
use proto::platform::{ClassifyInputRequest, OutputWindow, Verdict};
use tokio::net::TcpListener;
use tokio_stream::wrappers::TcpListenerStream;
use tokio_stream::{Stream, StreamExt};
use tonic::{Request, Response, Status, Streaming};

use crate::classifier::Classifier;

pub struct SafetyService {
    classifier: Arc<Classifier>,
}

fn verdict(c: &Classifier, seq: u64, text: &str) -> Verdict {
    match c.classify(text) {
        Some(category) => Verdict {
            seq,
            allowed: false,
            category,
        },
        None => Verdict {
            seq,
            allowed: true,
            category: String::new(),
        },
    }
}

#[tonic::async_trait]
impl Safety for SafetyService {
    type ClassifyOutputStream = Pin<Box<dyn Stream<Item = Result<Verdict, Status>> + Send>>;

    async fn classify_input(
        &self,
        request: Request<ClassifyInputRequest>,
    ) -> Result<Response<Verdict>, Status> {
        Ok(Response::new(verdict(
            &self.classifier,
            0,
            &request.into_inner().text,
        )))
    }

    async fn classify_output(
        &self,
        request: Request<Streaming<OutputWindow>>,
    ) -> Result<Response<Self::ClassifyOutputStream>, Status> {
        let classifier = self.classifier.clone();
        // the response stream ends when the client closes its side
        let out = request
            .into_inner()
            .map(move |w| w.map(|w| verdict(&classifier, w.seq, &w.text)));
        Ok(Response::new(Box::pin(out)))
    }
}

pub async fn serve(listener: TcpListener, classifier: Classifier) -> anyhow::Result<()> {
    let svc = SafetyServer::new(SafetyService {
        classifier: Arc::new(classifier),
    });
    tonic::transport::Server::builder()
        .add_service(svc)
        .serve_with_incoming_shutdown(TcpListenerStream::new(listener), common::shutdown::signal())
        .await?;
    Ok(())
}
