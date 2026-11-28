fn main() -> Result<(), Box<dyn std::error::Error>> {
    // SAFETY: build scripts are single-threaded; nothing else reads the environment concurrently.
    unsafe { std::env::set_var("PROTOC", protoc_bin_vendored::protoc_bin_path()?) };
    tonic_prost_build::configure()
        .compile_protos(&["../../proto/platform.proto"], &["../../proto"])?;
    // Client only: the Inference Layer owns the server side of this contract.
    tonic_prost_build::configure()
        .build_server(false)
        .compile_protos(
            &["../../../inference/proto/inference.proto"],
            &["../../../inference/proto"],
        )?;
    Ok(())
}
