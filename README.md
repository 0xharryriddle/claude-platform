# Build Claude Platform from scratch

Dự án học system design bằng cách tự build lại, ở dạng tối giản, kiến trúc của một nền tảng AI kiểu Anthropic/Claude Platform: từ edge tới inference engine.

Mục tiêu là hiểu và chứng minh từng cơ chế, không phải làm framework:

- mỗi cơ chế có test chứng minh;
- mỗi đánh đổi có số đo.

Muốn dùng production thì xem vLLM, SGLang, mistral.rs, Dynamo, Envoy, Temporal…

## Lộ trình

| Lớp | Nội dung | Trạng thái |
|---|---|---|
| **Layer 3: Inference** ([`inference/`](inference/)) | Mini inference engine Rust + candle, CPU, SmolLM2-135M. Gồm: paged KV cache + prefix cache, 2 attention kernel (gather vs paged), continuous batching, tách prefill/decode, router nhận biết KV | Đang build: xong Task 1–5/10 |
| Layer 2A: Messages API | Rust: rate limiter 2 tầng, tokenizer, safety, streaming SSE, billing | Chưa bắt đầu |
| Layer 2B: Managed Agents | Go: durable agent, event log, sandbox, egress proxy | Chưa bắt đầu |
| Layer 1 + Edge | Anycast, L4 Maglev, L7 P2C/draining | Chưa bắt đầu |

## Tài liệu

- [Sổ tay kiến trúc](docs/architecture-guide.html): giải thích toàn bộ hệ thống, giao tiếp giữa các lớp, các vấn đề gặp phải, kèm bài tập.
- [Spec Layer 3](docs/specs/2026-11-28-layer3-inference-design.md)
- [Plan Layer 3](docs/plans/2026-11-28-layer3-inference.md)

## Chạy thử (Layer 3)

```bash
cd inference
cargo test                 # unit + property tests
./scripts/fetch-model.sh   # tải SmolLM2-135M (~270 MB) vào models/
```
