# Messages API Layer

*[English](README.md)*

Messages API Layer của **Build Claude Platform from scratch** gồm năm service
Rust nhỏ, đặt một endpoint `POST /v1/messages` tương thích Anthropic phía
trước [Inference Layer](../inference/). Đây là lớp nhận text vào và trả text ra.

| Service | Làm gì |
|---|---|
| `messages` | HTTP API (stream và không stream, tool use, stop sequences), tokenizer BPE tự viết, template ChatML, pipeline stream (bộ đệm UTF-8 → stop sequences → parser tool call → giữ lại để kiểm safety → SSE), cache auth, cache từ chối và hạn mức thuê ngay trong process |
| `auth` | API key lưu dạng SHA-256, hạn mức theo org |
| `ratelimit` | Ba token bucket cho mỗi org, kiểm và trừ nguyên tử bằng một script Lua |
| `safety` | Phân loại đầu vào, và một bidi stream chấm từng cửa sổ output (bộ phân loại giả theo từ khoá/regex) |
| `billing` | Chuyển outbox sang sổ cái idempotent (`SKIP LOCKED`, `ON CONFLICT DO NOTHING`) và đối soát |

Thiết kế: [spec](../docs/specs/2026-11-28-messages-api-layer-design.md) ·
các bước build: [plan](../docs/plans/2026-11-28-messages-api-layer.md) ·
khái niệm: [sổ tay chương 9](../docs/architecture-guide.vi.html#c9).

## Chạy thử

Cần Docker và tokenizer của Inference Layer (`../inference/scripts/fetch-model.sh`).

```bash
./scripts/up.sh                 # fake model; thêm --real-model để dùng SmolLM2-135M
source target/dev-keys.env      # ở terminal khác: PLATFORM_API_KEY, PLATFORM_TINY_KEY
```

Lệnh `curl` mẫu nằm trong [README tiếng Anh](README.md#run-it). Với
`--real-model`, câu hỏi "What is the capital of France?" nhận về câu trả lời
stream *"The capital of France is Paris."*

SDK Anthropic chính thức gọi được trực tiếp. Bản mới gửi key qua
`Authorization: Bearer`, và API chấp nhận cả cách này lẫn `x-api-key`:

```bash
uv run --no-project --with anthropic python scripts/e2e_sdk.py
```

## Test và số đo

```bash
cargo test --workspace          # test dùng bản giả, không cần Docker
./scripts/test-infra.sh         # thêm Redis và Postgres thật
```

- 98 test, coverage 84% số dòng. Tokenizer khớp 192 chuỗi mẫu sinh từ HF `tokenizers`.
- Overhead của riêng lớp này (từ lúc nhận request tới lúc gọi Inference Layer): p50 16 µs, p99 24 µs.
- Sau một lượt chạy với model thật: outbox và sổ cái khớp nhau tới từng token.

Bảng hành vi khi các phụ thuộc gặp sự cố có trong [README tiếng Anh](README.md#failure-behaviour).
