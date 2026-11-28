//! Generated gRPC contracts: the internal services of the Messages API Layer
//! (`platform`) and the client side of the Inference Layer (`inference`).

pub mod platform {
    tonic::include_proto!("platform");
}

pub mod inference {
    tonic::include_proto!("inference");
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn contracts_compile() {
        let r = platform::ReserveRequest {
            org_id: "demo".into(),
            limits: Some(platform::Limits {
                rpm: 60,
                input_tpm: 1000,
                output_tpm: 500,
            }),
            cost: Some(platform::Cost {
                requests: 1,
                input_tokens: 10,
                output_tokens: 20,
            }),
        };
        assert_eq!(r.limits.unwrap().rpm, 60);
        assert_eq!(r.cost.unwrap().output_tokens, 20);
        let g = inference::GenerateRequest {
            request_id: "r".into(),
            token_ids: vec![1, 2],
            max_tokens: 4,
            temperature: 0.0,
            seed: 0,
        };
        assert_eq!(g.token_ids, vec![1, 2]);
    }
}
