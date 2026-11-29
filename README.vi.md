# Build Claude Platform from scratch

*[English](README.md)*

Dự án học system design bằng cách tự build lại, ở dạng tối giản, kiến trúc của một nền tảng AI kiểu Anthropic/Claude Platform: từ edge tới inference engine.

Mục tiêu là hiểu và chứng minh từng cơ chế, không phải làm framework:

- mỗi cơ chế có test chứng minh;
- mỗi đánh đổi có số đo.

Muốn dùng production thì xem vLLM, SGLang, mistral.rs, Dynamo, Envoy, Temporal…

## Lộ trình

| Lớp | Nội dung | Trạng thái |
|---|---|---|
| **Inference Layer** ([`inference/`](inference/)) | Mini inference engine Rust + candle, CPU, SmolLM2-135M. Gồm: paged KV cache + prefix cache, 2 attention kernel (gather vs paged), continuous batching, tách prefill/decode, router nhận biết KV | Xong (Task 1–10), xem [README](inference/README.vi.md) |
| **Messages API Layer** ([`api/`](api/)) | Năm service Rust: `/v1/messages` tương thích Anthropic (stream, tool use), tokenizer BPE tự viết, rate limit 2 tầng, safety giữ lại output qua bidi stream, billing outbox | Xong (Task 1–10), xem [README](api/README.vi.md) |
| **Managed Agents Layer** ([`agents/`](agents/)) | Các service Go: agent loop bền vững trên event log Postgres có fencing, khôi phục sau crash bằng idempotency key, sandbox Docker, egress proxy terminate TLS (allowlist, chặn SSRF, gắn credential từ vault), trace OpenTelemetry | Xong (Task 1–11), xem [README](agents/README.vi.md) |
| Client & Edge Layer ([`edge/`](edge/), [`lab/`](lab/)) | **Edge:** lab container ở tầng packet: anycast bằng BGP (BIRD), load balancer L4 viết bằng XDP (Maglev, bảng flow, IP-in-IP, Direct Server Return), L7 gateway bằng Go (TLS 1.3, P2C, outlier ejection, drain). **Client** ([`web/`](web/)): UI chat bằng Svelte có nhánh hội thoại và panel soi từng request, phục vụ bởi BFF Go giữ key và đo thời gian upstream | Xong: Edge (Task 1–10) và Client Web UI (Task 1–8), xem README của [Edge](edge/README.vi.md) và [Web UI](web/README.vi.md) |

## Tài liệu

- [Sổ tay kiến trúc](docs/architecture-guide.vi.html) ([English](docs/architecture-guide.html)): giải thích toàn bộ hệ thống, giao tiếp giữa các lớp, các vấn đề gặp phải, kèm bài tập.
- [Spec Inference Layer](docs/specs/2026-11-28-layer3-inference-design.md)
- [Plan Inference Layer](docs/plans/2026-11-28-layer3-inference.md)

## Chạy thử

Nói chuyện với model qua toàn bộ nền tảng (cần Docker):

```bash
cd api && ./scripts/up.sh --real-model
```

Rồi làm theo [api/README.vi.md](api/README.vi.md). Chỉ chạy riêng Inference Layer:

```bash
cd inference
cargo test                    # toàn bộ test, không cần trọng số
./scripts/up.sh --fake-model  # chạy cả cụm
./scripts/fetch-model.sh      # tải SmolLM2-135M (~270 MB) vào models/
```
