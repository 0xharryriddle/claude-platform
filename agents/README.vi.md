# Managed Agents Layer

*[English](README.md) · Tiếng Việt*

Runtime agent bền vững viết bằng Go. Client tạo session, gửi một message, và
agent làm việc: gọi model, chạy tool trong container sandbox, gọi HTTPS qua
egress proxy (proxy giữ credential), và stream từng bước về. Giết worker giữa
chừng một turn thì worker khác đọc event log và làm tiếp.

Thiết kế: [spec](../docs/specs/2026-11-29-managed-agents-layer-design.md) ·
[plan](../docs/plans/2026-11-29-managed-agents-layer.md) ·
chương 10 sổ tay ([VI](../docs/architecture-guide.vi.html#c10)).

## Các service

| Module | Port | Vai trò | Mức tin cậy |
|---|---|---|---|
| `agentd/` | 8200 | REST/SSE API, worker pool, agent loop, vòng đời sandbox, event log | Ghi secret, không bao giờ đọc |
| `egress/` | 8300 | Proxy terminate TLS: allowlist theo session (`METHOD host/path`), chặn SSRF, gắn credential, audit, span HTTP | Service duy nhất đọc secret |
| `vault/` | 8320 | Kho secret AES-256-GCM; `PUT` bằng token của agentd, `GET` bằng token của egress, mọi lần đọc đều được audit | Giữ master key |
| `fakeapi/` | 8310 | API ngoài giả lập (issue), khử trùng theo `Idempotency-Key`, trả lời chậm 2 s | — |
| `scriptedmodel/` | 8090 | Messages API phát lại một kịch bản, cho demo tất định | — |
| `shared/` | — | Cấu hình session, token sandbox có ký, OpenTelemetry, helper DB | — |
| `sandbox/` | — | Image sandbox: Alpine, bash, Python, curl, helper `http-request` | Code không tin cậy chạy ở đây |

Sandbox chạy uid 1000, root read-only, `/workspace` là tmpfs, bỏ mọi
capability, 1 CPU / 512 MB / 256 PID, trên một network internal mà peer duy nhất
là egress. Token sandbox (HMAC, chỉ cho một session) nằm trong URL proxy;
không credential API nào vào sandbox.

## Một turn chạy thế nào

```
client ──POST /messages──▶ agentd ──USER_MESSAGE──▶ event log (Postgres)
                              │ worker giành lease (epoch+1, ttl 10 s, renew 3 s)
                              ▼
            MODEL_REQUESTED → Messages API → MODEL_RESPONDED
            TOOL_INTENT (idempotency key) → sandbox → TOOL_RESULT   ← lặp
            ASSISTANT_DONE | FAILED (25 lần gọi model, 120 s/tool, 15 phút/turn)
```

Mỗi lần append đều có điều kiện: đúng `seq` kế tiếp và đúng epoch lease của
worker, nên worker đã mất lease không ghi được. Worker mới replay log:
`http_request` có INTENT mà chưa có RESULT thì chạy lại với cùng
`Idempotency-Key` (API khử trùng); lệnh shell thì không chạy lại, model được báo
là lệnh có thể đã chạy xong hoặc chưa. Trace: mỗi turn một trace,
`AGENT` → `CHAT_MODEL` / `TOOL` → `HTTP` (egress ghi), xem trong Jaeger.

## API

Xác thực bằng `x-api-key` hoặc `Authorization: Bearer`, kiểm tra qua service
auth của Messages API Layer (hoặc `--dev-keys` khi demo). Lỗi dùng envelope
lỗi của Anthropic. Bảng endpoint: xem [README tiếng Anh](README.md#api).

## Chạy thử

Cần Docker, Go 1.25, `openssl`, `jq`.

```bash
./scripts/up.sh              # compose (Postgres, Jaeger, egress, vault, fakeapi) + scripted-model + agentd
./scripts/demo.sh            # terminal khác: một session, stream event, rồi in issue của fakeapi
./scripts/crash-demo.sh      # SIGKILL agentd sau INTENT của http_request; turn vẫn xong với đúng một issue
./scripts/security-check.sh  # các phép thử bảo mật từ network sandbox, kèm dòng audit
```

Jaeger UI: <http://127.0.0.1:16686> (service `agentd`). Khi Messages API Layer
đang chạy (`../api/scripts/up.sh --real-model`), `./scripts/up.sh --real-model`
dùng nó cho model và cho API key.

## Test

```bash
GOTOOLCHAIN=local go test ./...                       # trong từng module: unit test, fake trong bộ nhớ
AGENTS_DOCKER_TESTS=1 ./scripts/test-infra.sh         # mọi module, có Postgres và Docker
```

## Kết quả

Đo trên máy này (Go 1.25, Docker Desktop):

- **104 test** trong sáu module, đều pass với Postgres và Docker
  (`AGENTS_DOCKER_TESTS=1 ./scripts/test-infra.sh`). Coverage **81,1 %** phần
  code viết tay (59,2 % nếu tính cả code protobuf sinh tự động và phần nối dây
  trong `main.go`, vốn được các script dưới đây chạy qua).
- `demo.sh`: agent theo kịch bản viết `report.py`, chạy nó trong sandbox và tạo
  issue #1; fakeapi ghi nhận đúng token vault mà egress gắn vào, còn môi trường
  và file trong sandbox không chứa credential nào.
- `crash-demo.sh`: giết agentd khi request tạo issue đang bay; INTENT ở epoch 1,
  RESULT và phần còn lại của turn ở epoch 2, fakeapi có đúng một issue.
- `security-check.sh`: từ network sandbox không có đường trực tiếp ra Internet,
  `169.254.169.254`, Postgres, vault hay host; proxy trả 407 khi thiếu token;
  có token thì host ngoài allowlist bị `denied_allowlist`, còn mọi đích nội bộ,
  kể cả đã nằm trong allowlist, bị `denied_ssrf`. Mỗi lần từ chối đều có dòng
  audit.
- Jaeger: mỗi turn một trace, `AGENT` → `CHAT_MODEL` / `TOOL`, span `HTTP` của
  egress nằm dưới `tool http_request`.
- Với `--real-model`, một session đi qua Messages API Layer (key được service
  auth kiểm tra qua gRPC) và SmolLM2-135M trả lời: "…the capital of France is
  Paris."
