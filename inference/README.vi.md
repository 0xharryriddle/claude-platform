# Inference Layer: mini inference engine cho LLM

*[English](README.md)*

Inference Layer của **Build Claude Platform from scratch** là một engine nhỏ viết
bằng Rust, chỉ chạy CPU, phục vụ model [SmolLM2-135M](https://huggingface.co/HuggingFaceTB/SmolLM2-135M-Instruct).
Engine dùng đúng các cơ chế của hệ thống inference production, nhưng đủ nhỏ để
đọc hết trong một buổi chiều.

| Cơ chế | File | Tương đương production |
|---|---|---|
| Paged KV cache, prefix cache theo block hash, LRU | `src/kv.rs` | vLLM PagedAttention, SGLang RadixAttention |
| Hai kernel attention: gather (dùng op của framework) và paged (tự viết, online softmax) | `src/attention/` | kernel FlashAttention / paged attention |
| Llama forward (GQA, RoPE, RMSNorm, SwiGLU) trên candle | `src/model.rs` | model runner |
| Continuous batching, chunked prefill, backpressure, preempt + tính lại | `src/scheduler.rs` | scheduler của vLLM / SGLang |
| Node gRPC kèm stream sự kiện KV | `src/node.rs` | engine worker |
| Tách prefill (decode chủ động kéo KV), fallback tại chỗ | `src/node.rs` | NVIDIA Dynamo, Mooncake |
| Router theo KV cache, shed tải | `src/gateway.rs` | router Dynamo, llm-d |
| Benchmark | `src/bench.rs` | — |

Thiết kế nằm ở [spec](../docs/specs/2026-11-28-layer3-inference-design.md), các
bước build nằm ở [plan](../docs/plans/2026-11-28-layer3-inference.md).

## Chạy nhanh

```bash
cargo test                          # toàn bộ test (fake model, không cần trọng số)
./scripts/up.sh --fake-model        # cả cụm, không cần trọng số
```

Với model thật (tải khoảng 270 MB):

```bash
./scripts/fetch-model.sh            # tải về models/smollm2-135m/
./scripts/up.sh --attn paged
MODEL_DIR=models/smollm2-135m cargo test --release -- --ignored --test-threads=1
```

Engine nhận token id, không nhận text. Tokenizer thuộc lớp Messages API.

## Benchmark

```bash
./target/release/inference --role bench --micro
./target/release/inference --role bench --nodes 127.0.0.1:7200,127.0.0.1:7201
```

| Thí nghiệm | Cờ | Câu hỏi |
|---|---|---|
| Overhead ngoài compute | `--batch 1` so với `32` | Ở batch nhỏ, phần ngoài compute chiếm bao nhiêu? |
| Framework hay tự viết | `--attn gather` so với `paged` | Từ độ dài context nào kernel tự viết đáng công? |
| Prefix cache | `--no-prefix-cache` | System prompt chung giúp giảm TTFT bao nhiêu? |
| Router | `--route rr` so với `score` | Định tuyến theo cache tốt hơn round robin bao nhiêu? |
| Tách prefill | `--prefill-threshold` | Khi nào tách prefill có lợi? |

Kết quả đầu tiên trên CPU laptop: kernel paged nhanh hơn gather khoảng 3–25
lần và đạt khoảng 1/3 băng thông memcpy. Lý do: gather tốn phần lớn thời gian
chép block thành tensor liền mạch, mà decode lại bị giới hạn bởi băng thông
bộ nhớ. Bảng chi tiết xem bản [English](README.md#first-results-laptop-cpu-release-build).
