//! gRPC front of the auth store.

use std::sync::Arc;

use proto::platform::{
    VerifyKeyRequest, VerifyKeyResponse,
    auth_server::{Auth, AuthServer},
};
use tokio::net::TcpListener;
use tokio_stream::wrappers::TcpListenerStream;
use tonic::{Request, Response, Status};

use crate::store::AuthStore;

pub struct AuthService {
    store: Arc<AuthStore>,
}

#[tonic::async_trait]
impl Auth for AuthService {
    async fn verify_key(
        &self,
        request: Request<VerifyKeyRequest>,
    ) -> Result<Response<VerifyKeyResponse>, Status> {
        let hash: [u8; 32] = request
            .into_inner()
            .key_sha256
            .try_into()
            .map_err(|_| Status::invalid_argument("key_sha256 must be 32 bytes"))?;
        let found = self.store.verify(&hash).await.map_err(|e| {
            eprintln!("auth: verify failed: {e:#}");
            Status::unavailable("key store unavailable")
        })?;
        Ok(Response::new(match found {
            Some((org_id, limits)) => VerifyKeyResponse {
                valid: true,
                org_id,
                limits: Some(limits),
            },
            None => VerifyKeyResponse::default(),
        }))
    }
}

/// Serves until the listener fails or the process ends.
pub async fn serve(listener: TcpListener, store: AuthStore) -> anyhow::Result<()> {
    let svc = AuthServer::new(AuthService {
        store: Arc::new(store),
    });
    tonic::transport::Server::builder()
        .add_service(svc)
        .serve_with_incoming_shutdown(TcpListenerStream::new(listener), common::shutdown::signal())
        .await?;
    Ok(())
}
