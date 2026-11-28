pub mod cli;

pub mod pb {
    tonic::include_proto!("inference");
}
pub mod kv;
