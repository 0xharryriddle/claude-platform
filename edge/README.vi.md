# Edge Layer

*[English](README.md) · Tiếng Việt*

Đường đi mạng từ client tới Messages API, dựng ở tầng packet trong một lab
container: anycast bằng BGP thật, load balancer L4 viết bằng XDP (consistent
hashing Maglev, bảng flow, IP-in-IP, Direct Server Return) và L7 gateway viết
bằng Go (TLS 1.3, P2C, health check, outlier ejection, drain). Đây là nửa đầu
của Client & Edge Layer; nửa sau là Client Web UI.

Thiết kế: [spec](../docs/specs/2026-11-29-edge-layer-design.md) ·
[plan](../docs/plans/2026-11-29-edge-layer.md) ·
chương 8 sổ tay ([VI](../docs/architecture-guide.vi.html#c8)).

## Lab

Mười lăm container privileged trên các network Docker `internal`, chạy trong
VM của Docker Desktop; host không cần `sudo` và network của host không bị đụng.
Sơ đồ topology và bảng thành phần: xem [README tiếng Anh](README.md#the-lab).

- **Anycast:** mỗi L4 quảng bá VIP `10.100.0.1/32` khi còn L7 khoẻ; router PoP
  gộp các đường bằng nhau thành ECMP (hash 5-tuple); isp ưu tiên PoP A, PoP B
  dự phòng.
- **L4 (XDP, `l4/bpf/xdp.c`):** TCP tới `VIP:443` → bảng flow (LRU) rồi bảng
  Maglev (65 537 slot) → thêm header IPv4 ngoài → `XDP_TX` tới MAC của L7.
  Control plane (`cmd/l4`) health-check `/healthz` của từng L7, dựng lại bảng,
  xoá flow của L7 chết (giữ flow của L7 đang drain), bật/tắt quảng bá BIRD.
- **L7 (`cmd/l7`):** `tunl0` gỡ gói IP-in-IP, VIP nằm trên `lo` nên trả lời
  thẳng cho client (DSR); TLS 1.3, h2c tới backend, `request-id` và
  `traceparent`, P2C, health check chủ động, outlier ejection, drain khi nhận
  SIGTERM.
- **Backend giả (`cmd/backend`) và `edgeload`:** Messages API giả (JSON hoặc
  SSE) chỉnh được độ trễ và tỉ lệ lỗi; `edgeload` đếm request thành công, lỗi
  HTTP, stream đứt trước `message_stop`, lỗi kết nối.

Drain một L7: `/healthz` trả 503 → L4 không giao flow mới (flow cũ vẫn giữ nhờ
bảng flow) → sau 3 s L7 đóng listener và gửi GOAWAY HTTP/2 → stream đang chạy
chạy hết, hoặc bị cắt khi hết cửa sổ drain.

## Chạy thử

Cần Docker Desktop (VM Linux có XDP, IP-in-IP, BTF), Go 1.25, `openssl`, `jq`.

```bash
lab/scripts/up.sh              # build image, bật 15 node (--bfd để bật BFD)
lab/scripts/check-path.sh      # một request stream và một body 200 KB qua toàn bộ edge
lab/scripts/test-lab.sh        # mọi phép đo bên dưới kèm ngưỡng (~15 phút)
lab/scripts/down.sh
```

`up.sh` thêm một rule vào VM của Docker Desktop:
`iptables -I DOCKER-USER -i edge-+ -o edge-+ -j ACCEPT`. VM chạy
`br_netfilter`, nên rule cô lập của Docker cho network internal drop mọi packet
bridged có đích ngoài subnet, tức là mọi packet được route trong lab. Rule chỉ
khớp traffic giữa các bridge của lab và mất khi VM khởi động lại.

## Test

```bash
cd edge && GOTOOLCHAIN=local go test -race ./...   # unit test (test XDP bị skip)
lab/scripts/test-priv.sh ./...                     # tất cả, gồm XDP qua BPF_PROG_TEST_RUN, trong container privileged
```

## Kết quả

RESULTS_PLACEHOLDER
