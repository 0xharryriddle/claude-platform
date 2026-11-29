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

Đo trên máy này (Go 1.25, Docker Desktop 4.56, kernel VM 6.12, XDP generic
mode), tất cả qua `lab/scripts/test-lab.sh` (8/8 PASS):

- **Test:** 54 test Go, trong đó 7 test chạy chương trình XDP trên frame tự
  dựng bằng `BPF_PROG_TEST_RUN`. Coverage **85,1 %** phần code viết tay
  (67,4 % nếu tính cả binding bpf2go sinh tự động và phần nối dây `cmd/`).
- **Maglev:** bỏ 1 trong 10 backend thì 10,2 % bảng đổi chủ (0,2 % thuộc
  backend khác); `hash % N` đổi 90 %.
- **Failover anycast** (pop-a-rtr bị "hố đen"): 5,3–8,5 s với hold timer 9 s,
  khoảng 1 s với BFD (300 ms × 3; probe timeout 1 s nên đây là cận trên).
- **L4 churn:** 50 stream, l4-a2 rời nhóm ECMP → 0 stream đứt. 90 stream,
  l7-a3 chết khi tắt bảng flow → Maglev chỉ làm đứt stream của l7-a3 (27–36 %
  tổng số), hash modulo làm đứt 67–72 % (của l7-a3 cộng một nửa số còn lại).
- **Drain:** 100 stream khoảng 10 s, SIGTERM l7-a1 → 0 lỗi, kết nối mới chỉ
  tới l7-a2/l7-a3. Với stream khoảng 30 s và cửa sổ 20 s → đúng 34 stream của
  l7-a1 bị cắt, và l7-a1 ghi log `cut=34`.
- **DSR:** 20 stream 2 000 token: L4 chỉ thấy 6,5–7,6 % số byte mà L7 gửi
  (chiều client → server: request, ACK, bắt tay TLS).
- **P2C** (backend-3 chậm gấp 5; 600 request, 30 đồng thời): random gửi 30 %
  request vào backend chậm (trung bình 415 ms), round-robin 33 % (432 ms),
  least 10 % (266 ms), P2C 12 % (282 ms); p99 của mọi policy đều khoảng
  920 ms vì vẫn hơn 1 % request tới backend chậm. Khi có thông tin chính xác
  tại chỗ, `least` tốt ngang P2C; mô phỏng herd (10 balancer dùng chung số liệu
  tải làm mới mỗi 5 tick) cho thấy vì sao không dùng nó: đỉnh tải trung bình
  189,8 với `least` so với 40,7 với P2C (tải trung bình 25). Với thông tin cũ
  như vậy, random (32,9) còn nhỉnh hơn P2C.
- **Outlier ejection** (backend-2 trả 500 cho mọi request): mỗi L7 ở PoP A
  loại nó sau 5 lỗi; client thấy 15–16 lỗi trên 600 request (2,5 %).
- Body request 200 KB đi qua được đường đóng gói (MTU 1480 phía client, 1500
  trong PoP).
