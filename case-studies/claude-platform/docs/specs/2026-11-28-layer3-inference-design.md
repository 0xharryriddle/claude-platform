# Layer 3 — Mini Inference Engine & Accelerator Plane (Design Spec)

- **Ngày:** 2026-11-28
- **Trạng thái:** Đã duyệt thiết kế, chờ review spec
- **Phạm vi:** Sub-project đầu tiên của bản mô phỏng Claude Platform (`case-studies/claude-platform/`). Chỉ Layer 3 — Layer 1/2A/2B/Edge/Migration là các spec sau.

## 1. Mục tiêu & bối cảnh

Mô phỏng phần Layer 3 trong tài liệu kiến trúc tổng thể (Inference Gateway + KV-Cache-Aware Prefix Router, Prefill/Decode tách rời, PagedAttention, Continuous Batching, KV pool) ở dạng **minimal để học**, nhưng cùng *kiến trúc* với hệ thống production.

Lưu ý: Anthropic không công khai chi tiết inference stack. "Tương đương" ở đây nghĩa là bám pattern chuẩn ngành mà tài liệu mô tả (vLLM, SGLang, DistServe, Mooncake, NVIDIA Dynamo).

**Câu hỏi học tập trung tâm:** "Tự sở hữu toàn bộ stack (native) có đáng so với dùng framework không?" — trả lời bằng **đo đạc** trên máy thật, không bằng tuyên bố.

**Success criteria**

1. Cụm 4 process (gateway, prefill, 2 decode) chạy SmolLM2-135M, stream token qua gRPC, greedy output xác định.
2. Request thứ hai cùng prefix được route về đúng node và trả `cached_tokens > 0`.
3. Client đọc chậm bị pause mà không làm chậm sequence khác; pool đầy thì preempt + recompute đúng.
4. Kernel paged (B) khớp kernel gather (A) (sai số < 1e-4); bench in ra được bảng so sánh A vs B theo ctx/batch và step-time breakdown.
5. Mỗi thí nghiệm ở §7 chạy được bằng một cờ.

**Non-goals**

- GPU/CUDA (máy chưa có CUDA toolkit, đĩa còn ~5 GB). Thiết kế không phụ thuộc thiết bị; bật GPU là việc sau.
- KV tier SSD/offload, RDMA thật, custom SIMD intrinsics, chất lượng output của model.
- Tokenizer trong engine (engine nhận/trả token id; tokenizer thuộc Layer 2A, CLI test dùng crate `tokenizers`).
- Auth, rate limit, billing (thuộc Layer 2A).

## 2. Môi trường & ràng buộc

| Hạng mục | Giá trị |
|---|---|
| Máy | 12 luồng CPU, 15 GB RAM (~6 GB trống), RTX 3050 4 GB (chưa dùng) |
| Ngôn ngữ | Rust (stable), `candle-core`/`candle-nn` (CPU), `tonic`/`prost`, `tokio`, `rayon`, `xxhash-rust` |
| Model | `HuggingFaceTB/SmolLM2-135M-Instruct`, safetensors ~270 MB. Config đọc từ `config.json` (30 layer, 9 q-head, 3 kv-head, head_dim 64, vocab 49152 — xác minh khi tải) |
| Tham chiếu đúng | `candle-transformers` llama (để so logits) |

## 3. Topology & luồng request

```text
            Layer 2A (sau này) / CLI test
                     │ gRPC Gateway.Generate(token_ids) → stream token_id
                     ▼
        ┌──────────────────────────┐
        │  gateway  :7000          │  block hash, cluster prefix index (hint),
        │                          │  Score = α·T_saved − β·T_queue
        └──────┬───────────────────┘
               │ Node.Generate (+ prefill_addr nếu cần remote prefill)
               ▼
   ┌────────────────┐  Node.Prefill   ┌────────────────┐  ┌────────────────┐
   │ prefill :7100  │◀────────────────│ decode-0 :7200 │  │ decode-1 :7201 │
   │ pool + prefix  │═══ KvBlock ════▶│ continuous batching + paged KV    │
   │ cache riêng    │   (stream)      │ + prefix cache                     │
   └────────────────┘                 └────────────────┘  └────────────────┘
```

- **Một crate, một binary**: `inference --role gateway|prefill|decode|bench`.
- **Routing (gateway):**
  1. Tính chuỗi hash block (§4) của prompt.
  2. Với mỗi decode node: `cached_blocks(i)` = số block đầu liên tiếp có trong index của node i; `T_saved(i) ∝ cached_blocks(i)·16`, `T_queue(i) ∝ queue_tokens(i)`. Chọn `argmax α·T_saved − β·T_queue` (`--route score`) hoặc round-robin (`--route rr`).
  3. Nếu `uncached_tokens > --prefill-threshold` (mặc định 256) → gửi kèm `prefill_addr`.
- **Remote prefill (decode-initiated, kiểu Dynamo):** decode node cấp sẵn block cho phần thiếu, đặt seq ở trạng thái `AwaitingKv`, gọi `Prefill(token_ids, missing_blocks)` sang prefill node. Prefill node dùng pool + prefix cache riêng (cùng code), tính KV toàn prompt, chỉ stream về các block decode thiếu. Decode node sở hữu bộ nhớ của mình → không có block mồ côi.
- **Index cache ở gateway:** cập nhật qua stream `KvEvents` mà gateway subscribe tới từng node (batch 50 ms, kèm tải). Index là **gợi ý**, không phải nguồn sự thật — node luôn tự tra cache của mình.

## 4. Bộ nhớ KV & prefix cache (mỗi node prefill/decode)

- **Kích thước:** KV/token = 2 × 30 × 3 × 64 × 4 B ≈ 45 KB; block 16 token ≈ 720 KB; mặc định `--kv-blocks 512` ≈ 360 MB (~8k token).
- **Layout:** một `Vec<f32>` block-major: `[block][layer][K|V][kv_head][slot 0..15][head_dim]`. Một block liền mạch → transfer = một lần ghi slice. (vLLM dùng layer-major vì kernel chạy theo layer; ta chọn block-major để transfer đơn giản.)
- **Thành phần:**

| Thành phần | Trách nhiệm |
|---|---|
| `BlockPool` | Storage, free list, `refcount[block]` |
| `Sequence` | `block_table: Vec<BlockId>`, `len`; token i ở `table[i/16]`, slot `i%16` |
| `PrefixCache` | `HashMap<BlockHash, BlockId>`, chỉ block **đầy** |
| Evictable LRU | Block đã cache có `refcount == 0`; giữ để tái dùng, chỉ thu hồi khi cần |

- **Hash:** `H_k = xxh3_128(H_{k-1} ‖ tokens[16k..16k+16])`, `H_{-1} = 0`. Chuỗi hash ở mức block ≡ radix tree cạnh = block (cách vLLM); SGLang dùng radix mức token — không làm.
- **Vòng đời:** (1) tra chuỗi hash tới miss đầu tiên, hit → `refcount+=1`, gỡ khỏi LRU; (2) cấp block mới từ free list, hết thì evict LRU cũ nhất → xoá khỏi `PrefixCache`, phát `removed`; (3) block vừa đầy → hash, thêm vào cache, phát `stored`; (4) kết thúc → `refcount-=1`, về 0 thì vào LRU.
- **Đơn giản hoá:** không copy-on-write (chỉ share block đầy; block cuối dở luôn riêng), pool 1 tầng.
- **Bất biến:** `free + evictable + in_use == N`; refcount ≥ 0; mọi entry trong `PrefixCache` trỏ tới block có nội dung tương ứng.

## 5. Scheduler & backpressure

- **Thread model:** mỗi node một **engine thread** sở hữu toàn bộ state (không lock). gRPC handlers (tokio) giao tiếp với engine qua channel. Compute chạy trên engine thread; candle/rayon tự song song bên trong.
- **Hàng đợi:** `waiting` (mới / preempted ở đầu / `AwaitingKv`), `running`, `paused` (giữ KV, không compute).
- **Mỗi step:**
  1. Drain inbox: request mới, cancel, KV đã về.
  2. Backpressure: mỗi seq có output channel bounded 32. Đầy → `paused`; có chỗ → `running`; receiver đóng → kết thúc + giải phóng.
  3. Xếp batch theo `--step-tokens` (mặc định 256): mọi decode seq 1 token, phần còn lại cho **chunked prefill** từ `waiting`. Chỉ admit khi đủ block + watermark 5%.
  4. Cấp block; thiếu → **preempt** theo thứ tự: paused lâu nhất, rồi running admit gần nhất. Preempt = giải phóng block, ghép output đã sinh vào prompt, đẩy lên đầu `waiting` (recompute; block đầy còn trong LRU nên thường hit cache).
  5. Forward varlen batch (token nối nhau + positions + block tables).
  6. Sample (greedy mặc định; temperature + seed tuỳ chọn), gửi token, kiểm tra `eos`/`max_tokens`.
  7. Ghi timing: schedule / gather / compute / sample.
- **Pause timeout:** `--pause-timeout` (mặc định 60 s local) → huỷ seq.

## 6. Model & kernel attention

**Forward (Llama, tự viết trên tensor candle):** embed → mỗi layer: RMSNorm → q,k,v proj → RoPE → scatter k,v vào slot pool → `Attention` → o_proj → residual → RMSNorm → SwiGLU MLP → residual → final norm → `lm_head` (tied) **chỉ cho token cuối mỗi seq**. Trọng số qua `VarBuilder` mmap safetensors.

**Trait:**

```rust
trait Attention {
    // q: [tokens, n_heads, head_dim] → cùng shape
    fn forward(&self, q: &Tensor, layer: usize, batch: &BatchMeta, pool: &BlockPool) -> Tensor;
}
// BatchMeta: mỗi seq = (query range, context len, block table)
```

| | A — `GatherAttention` ("framework") | B — `PagedAttention` ("own the stack") |
|---|---|---|
| Cách làm | Copy block → K,V liền mạch → repeat_kv (GQA) → matmul/mask/softmax/matmul của candle | Rust thuần, đi theo block table, đọc K,V **trực tiếp** từ pool, online softmax một lượt (lõi FlashAttention), tích luỹ V |
| Bộ nhớ | Copy KV + nhân 3× (9/3 head) | Zero-copy, map `head → kv_head` |
| Song song | candle | `rayon` theo (seq, head) |

Chọn bằng `--attn gather|paged`. B dựa vào auto-vectorization; SIMD tay là bài nâng cao sau.

## 7. Benchmark & thí nghiệm

- **Micro** (`--role bench --micro`): kernel A vs B, ctx 128→4096 × batch 1→32; báo µs và băng thông hiệu dụng (byte KV đọc / thời gian), so với băng thông memcpy đo trên máy (roofline thô).
- **Macro** (`--role bench`): N client đồng thời vào gateway, chỉnh tỉ lệ shared-prefix và slow-reader; báo TTFT p50/p99, TPOT, throughput, cache hit rate, step-time breakdown (lấy qua `Node.Stats`). Xuất JSON lines + bảng tóm tắt.

| Thí nghiệm | Cờ | Câu hỏi |
|---|---|---|
| Runtime overhead | `--batch 1` vs `32` | Overhead ngoài compute chiếm bao nhiêu ở batch nhỏ? |
| Framework vs native | `--attn gather\|paged` | Từ ctx nào kernel tự viết đáng? |
| Prefix cache | `--no-prefix-cache` | TTFT giảm bao nhiêu với system prompt chung? |
| Router | `--route rr\|score` | Định tuyến theo cache vs round-robin? |
| Disaggregation | `--prefill-threshold` (∞ = tắt) | Khi nào tách prefill có lợi? |

## 8. Hợp đồng gRPC (`proto/inference.proto`)

```proto
syntax = "proto3";
package inference;

service Gateway {
  rpc Generate(GenerateRequest) returns (stream GenerateEvent);
}
service Node {
  rpc Generate(NodeGenerateRequest) returns (stream GenerateEvent);
  rpc Prefill(PrefillRequest) returns (stream KvBlock);
  rpc KvEvents(Empty) returns (stream KvEventBatch);
  rpc Stats(Empty) returns (NodeStats);
}

message Empty {}
message GenerateRequest { string request_id = 1; repeated uint32 token_ids = 2;
                          uint32 max_tokens = 3; float temperature = 4; uint64 seed = 5; }
message GenerateEvent   { oneof e { uint32 token_id = 1; Finish finish = 2; } }
enum Reason { STOP = 0; LENGTH = 1; CANCELLED = 2; ERROR = 3; }
message Finish { Reason reason = 1; uint32 prompt_tokens = 2;
                 uint32 cached_tokens = 3; uint32 output_tokens = 4; }
message NodeGenerateRequest { GenerateRequest req = 1; optional string prefill_addr = 2; }
message PrefillRequest { string request_id = 1; repeated uint32 token_ids = 2;
                         repeated uint32 missing_blocks = 3; }
message KvBlock { uint32 block_index = 1; bytes data = 2; }      // f32 LE, ~720 KB
message KvEventBatch { repeated bytes stored = 1; repeated bytes removed = 2;  // 16-byte hash
                       uint32 queue_tokens = 3; uint32 free_blocks = 4; bool snapshot = 5; }
message NodeStats { uint64 steps = 1; uint64 schedule_us = 2; uint64 gather_us = 3;
                    uint64 compute_us = 4; uint64 sample_us = 5; uint64 prompt_tokens = 6;
                    uint64 cached_tokens = 7; uint64 output_tokens = 8;
                    uint32 running = 9; uint32 paused = 10; uint32 waiting = 11; }
```

- `cached_tokens` phục vụ billing prompt-cache ở Layer 2A.
- Transfer KV qua gRPC thay RDMA tốn thêm một lần copy protobuf — bench sẽ phản ánh chi phí này.

## 9. Xử lý lỗi

| Sự cố | Xử lý |
|---|---|
| Decode node chết | Stream `KvEvents` đứt → gateway gỡ node khỏi index/ứng viên; stream đang chạy kết thúc `ERROR` (Layer 2A retry với idempotency key); reconnect backoff, node gửi `snapshot=true` |
| Prefill lỗi / timeout 10 s | Decode giải phóng block đã cấp, **fallback prefill tại chỗ** |
| Index gateway lệch | Chỉ làm sai ước lượng hit; đúng đắn không đổi vì node tự tra cache |
| Gateway restart | Index rỗng; node gửi snapshot khi được subscribe lại |
| Input sai (validate ở gateway) | token id < vocab; `len + max_tokens` ≤ ctx tối đa từ config; `max_tokens > 0`; số block ≤ pool → `INVALID_ARGUMENT` / `RESOURCE_EXHAUSTED` |
| Quá tải | Mọi node `queue_tokens > --max-queue-tokens` → shed `RESOURCE_EXHAUSTED` |
| Engine thread panic | Fail fast (process thoát), không khôi phục state |

## 10. Chiến lược test (mục tiêu coverage 80%)

- **Unit/property:** bất biến `BlockPool`/`PrefixCache`, chuỗi hash, A ≡ B trên block table ngẫu nhiên, validation.
- **Model:** logits vs `candle-transformers` llama, max abs diff < 1e-4 (chỉ chạy khi có `MODEL_DIR`).
- **Scheduler:** fake model (token cố định): slow reader → paused, pool đầy → preempt + recompute hit cache, cancel → trả block.
- **Integration in-process:** gateway + prefill + 2 decode trên port ngẫu nhiên với fake model: shared-prefix route đúng node + `cached_tokens > 0`; kill decode → reroute; prefill lỗi → fallback.
- **E2E smoke:** model thật, greedy với prompt cố định cho cùng chuỗi token mỗi lần.

## 11. Cấu trúc thư mục

```text
case-studies/claude-platform/
  docs/specs/2026-11-28-layer3-inference-design.md
  inference/
    Cargo.toml  build.rs  proto/inference.proto
    src/main.rs            # --role dispatch, flags
        model.rs           # Llama forward
        kv.rs              # BlockPool, Sequence, PrefixCache, hash
        attention/mod.rs   # trait + BatchMeta
        attention/gather.rs
        attention/paged.rs
        scheduler.rs       # engine thread
        node.rs            # gRPC Node (prefill + decode)
        gateway.rs         # router + index
        bench.rs
    scripts/fetch-model.sh  scripts/up.sh
    tests/
```

## 12. Rủi ro & quyết định mở

- **Hiệu năng CPU:** forward 135M trên CPU có thể chỉ vài chục tok/s ở batch 1 — đủ để quan sát cơ chế; nếu quá chậm, giảm `--kv-blocks`/ctx trong bench.
- **Hằng số α, β:** khởi tạo từ đo đạc (thời gian prefill/token và thời gian step trung bình), để cờ `--alpha/--beta` chỉnh tay.
- **Tải model (~270 MB):** hỏi người dùng trước khi tải ở giai đoạn implement.
