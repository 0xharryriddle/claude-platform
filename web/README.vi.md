# Client Web UI

*[English](README.md) · Tiếng Việt*

Client chat chạy trên trình duyệt cho [Messages API](../api/), kèm panel soi
nội tạng từng request: L7 và backend nào trả lời, thời gian nằm ở chặng nào
(BFF → upstream và trong trình duyệt), số token, và log SSE thô. Đây là nửa
sau của Client & Edge Layer; nửa đầu là [Edge](../edge/README.vi.md).

Thiết kế: [spec](../docs/specs/2026-11-29-client-web-ui-design.md) ·
[plan](../docs/plans/2026-11-29-client-web-ui.md) ·
chương 7 sổ tay ([VI](../docs/architecture-guide.vi.html#c7)).
Sơ đồ và bảng thành phần: xem [README tiếng Anh](README.md).

- **BFF (`bff/`, Go stdlib):** phục vụ UI đã nhúng, liệt kê target mà không lộ
  URL hay key, proxy `POST /api/messages?target=NAME` kèm key, `request-id`,
  `traceparent`, flush từng chunk SSE, huỷ upstream khi trình duyệt huỷ, thêm
  `Server-Timing` (dns, connect, tls, ttfb).
- **Logic thuần (`ui/src/lib`):** parser SSE tăng dần (chịu được dòng và ký tự
  UTF-8 bị cắt giữa hai chunk), cây hội thoại có nhánh, context builder theo
  §7.1 (breakpoint `cache_control`), store `localStorage` lưu tối đa mỗi
  300 ms và khi đóng trang, không bao giờ ghi đè dữ liệu cũ không đọc được.
- **Component:** sidebar, thread tự cuộn, nhánh `‹ 1/2 ›`, thẻ lỗi (đếm ngược
  429, Retry), ô nhập an toàn với IME, nút Stop, markdown theo khối (không
  render HTML), panel Inspect.

## Chạy thử

Cần Go 1.25, Node 24 và pnpm.

```bash
pnpm --dir web/ui install && pnpm --dir web/ui build      # build vào web/bff/dist
(cd edge && go run ./cmd/backend --listen 127.0.0.1:8000)  # Messages API giả
(cd web/bff && go run . --targets ../targets.example.json) # http://127.0.0.1:8090
```

`targets.example.json` có `local` (backend giả) và `direct` (Messages API ở
`:8080`, key lấy từ `PLATFORM_API_KEY`). Mọi target trong file phải dùng được,
nên bỏ `direct` nếu API không chạy.

**Qua lab Edge** (target `edge` đi qua anycast, L4 XDP và L7):

```bash
docker compose -f lab/docker-compose.yml --profile web build web   # build trước, khi lab đang tắt
lab/scripts/up.sh
docker compose -f lab/docker-compose.yml --profile web up -d web
lab/scripts/check-web.sh
```

Build image trong lúc lab 15 node đang chạy đã làm VM của Docker Desktop sập
hai lần trên máy 16 GB, nên làm theo thứ tự trên.

## Test và kết quả

```bash
(cd web/bff && go test -race ./...)
pnpm --dir web/ui test
pnpm --dir web/ui build && pnpm --dir web/ui e2e   # Playwright, dùng Google Chrome có sẵn
```

- **BFF:** 15 test Go, coverage **85,5 %**.
- **Logic UI:** 54 test Vitest trên `src/lib`, coverage **100 %** số dòng.
- **Playwright:** 6 luồng PASS: stream, Stop giữ phần đã nhận, sửa câu hỏi tạo
  nhánh `2/2` và chuyển về được, reload còn lịch sử, 429 hiện
  `rate_limit_error` với đếm ngược và Retry, Inspect hiện `x-backend` và ttfb
  của BFF.
- **Lab:** qua target `edge`, `check-web.sh` nhận 200 qua `l7-a2` →
  `backend-1`, `Server-Timing: connect;dur=0.3, tls;dur=2.6, ttfb;dur=3.9`.
- **Bug do E2E tìm ra:** store ban đầu debounce 300 ms, mà stream đổi state ở
  mỗi token, nên không lưu gì cho tới khi stream xong; reload ngay sau câu trả
  lời là mất chat. Giờ lưu kiểu throttle và flush khi đóng trang.

## Học từ Open WebUI (không copy)

Học: cây hội thoại, markdown render bằng component, tự cuộn dừng khi người
dùng kéo lên, Enter an toàn với IME, dải xám trộn từ hai màu gốc. Không lấy:
sinh câu trả lời phía server qua socket.io (ở đây đóng tab là dừng), độ lớn
của nó. License của Open WebUI cấm gỡ branding khi vượt 50 người dùng, nên
không copy code hay giao diện.
