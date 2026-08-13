# 02 · 数据结构

审阅这套代码，三个概念必须先刻进脑子：**锁步约束**、**字节序约定**、**分组键**。几乎所有跨层 bug 都出在这三件事上。

## 三条设计主线

### 1. C↔Go↔proto 锁步

一个事件从内核到 proto 要经过三段独立代码，它们不共享定义，靠**固定偏移**拼接：

```
ebpf/headers/common.h  ──布局──▶  daemon/pkg/*/probe.go  ──字段──▶  daemon/api/agent.proto
   struct xxx_event_t              rawEventSize + Parse 偏移          message ProcessData / ...
   （packed，唯一真相源）            Go 镜像 struct                     （.pb.go 生成）
```

- C 侧 `__attribute__((packed))` 保证没有对齐填充，offset 就是字面 offset；
- Go 侧 `Parse(raw []byte)` 按 `[start:end]` 切片读，`rawEventSize` 是硬编码的字节数；
- proto 字段是 Go 解析结果的再映射。

**改了 C 结构体布局，必须同步改：** Go 镜像 + `rawEventSize` + `Parse` 偏移 + proto 字段 + `tests/*/object_spec_test.go`。`object_spec_test.go` 用 `ebpf.LoadCollectionSpec` 解析 `.o` 的 BTF 信息，把 map 的类型/key/value 大小/max_entries 与 Go 常量比对——这是这套锁步的自动守护（无需 root 即可跑）。

### 2. 字节序（只对网络探针有坑）

`inet_sock_set_state` tracepoint 的字段字节序不统一，实测（对照 `/sys/kernel/tracing/events/sock/inet_sock_set_state/format`）：

| 字段 | 到达 BPF 时 | C 侧处理 | 事件里存什么 |
|------|------------|----------|--------------|
| `dport`/`sport` | **已是主机序**（TP_fast_assign 已 `ntohs`） | 直接读，**不要** bswap | 主机序端口 |
| `saddr`/`daddr`（IPv4） | 网络序 | `bpf_ntohl`（bswap32） | 主机序 IPv4 |
| `saddr_v6`/`daddr_v6` | 网络序（128 位） | 原样 memcpy | 网络序字节，Go/Python 端用 `socket.inet_ntop` 还原 |

> ⚠️ 代码注释里专门标了「dport 不要 bswap」——历史上这里踩过坑。改网络探针时先查这张表。

其余三个探针（IO/CPU/内存）的事件字段只有整型计数与延迟，无字节序问题。**延迟单位链**：内核 `bpf_ktime_get_ns()` 是纳秒 → Go `Parse` 后除以 1000 转微秒 → proto/gRPC 全程微秒。

### 3. 分组键：四个探针各不相同

| 探针 | 在途 map | key | 聚合分组 | 原因 |
|------|----------|-----|----------|------|
| diskio | `start_times` | `(dev << 32) \| sector` | TGID | 同一扇区可能跨设备重复；IO 按进程归属 |
| cpusched | `wakeup_times` | TID | TID | 调度延迟本质是线程级 |
| memalloc | `reclaim_starts` | TGID | TGID | 直接回收是进程行为 |
| tcpconn | `conn_starts` | **skaddr（socket 指针，u64）** | (PID, family, daddr, dport) | SYN_SENT→ESTABLISHED 跨两个上下文（软中断），只能靠 socket 自己配对；一个进程连多个目标 → 多行 |

`conn_starts` 是唯一不按 pid 建 key 的 map。因为 ESTABLISHED 事件在 softirq 上下文跑，读不到当前任务，所以 pid/comm 必须在 SYN_SENT（`connect()` 的进程上下文）时就存进 map 值，事件里的 pid/comm 都是那一刻抓的。

## C 侧事件结构（`ebpf/headers/common.h`）

全部 packed，offset 即字面偏移。**这是唯一的布局真相源。**

### `io_event_t` — 36 字节（IO 延迟）

| offset | 大小 | 字段 | 说明 |
|--------|------|------|------|
| 0 | 4 | `pid` | TGID |
| 4 | 8 | `sector` | 扇区号（调试用） |
| 12 | 8 | `latency_ns` | issue→complete 纳秒 |
| 20 | 16 | `comm` | 进程名，非 NUL 结尾（`char[16]`） |

### `sched_event_t` / `mem_event_t` — 32 字节（调度 / 内存延迟）

| offset | 大小 | 字段 | 说明 |
|--------|------|------|------|
| 0 | 4 | `pid` | sched=TID，mem=TGID |
| 4 | 4 | `cpu` | CPU 编号（当前未聚合，占位） |
| 8 | 8 | `latency_ns` | sched=wakeup→run 排队延迟；mem=direct reclaim 时长 |
| 16 | 16 | `comm` | 进程名 |

两个结构体布局完全相同，只是语义与分组键不同。

### `net_event_t` — 52 字节（TCP 建连延迟）

| offset | 大小 | 字段 | 说明 |
|--------|------|------|------|
| 0 | 4 | `pid` | SYN_SENT 时的 TGID（见分组键） |
| 4 | 4 | `cpu` | 占位，未聚合 |
| 8 | 8 | `latency_ns` | SYN_SENT→ESTABLISHED 建连耗时 |
| 16 | 16 | `comm` | SYN_SENT 时的进程名 |
| 32 | 2 | `dport` | 目标端口，**主机序** |
| 34 | 2 | `family` | 2=AF_INET，10=AF_INET6 |
| 36 | 16 | `daddr` | 联合体：family=2 时低 4 字节是主机序 IPv4，其余 12 字节为零；family=10 时是完整 128 位网络序 IPv6 |

`daddr` 的 16 字节联合是 52 字节的关键成因。Go/Python 端按 family 决定怎么读。

### 计数器 map 值 — 24 字节（非 packed，刻意为之）

```c
struct alloc_count_t     { unsigned long long count; char comm[16]; };  // 24B
struct conn_fail_count_t { unsigned long long count; char comm[16]; };  // 24B
```

| offset | 大小 | 字段 |
|--------|------|------|
| 0 | 8 | `count`（u64，`__sync_fetch_and_add` 原子累加） |
| 8 | 16 | `comm` |

**为什么 NOT packed**：clang 在内核对 `count` 做原子自增时，如果结构体是 packed，`count` 可能不在自然对齐上，`-Waddress-of-packed-member` 会警告甚至生成错误代码。故意留出对齐让 `unsigned long long` 天然对齐。

### map 一览

| map | 类型 | key | value | 归属 |
|-----|------|-----|-------|------|
| `start_times` | HASH | u64 (dev\|sector) | 起点时间 | block_io |
| `io_events` | PERF_EVENT_ARRAY | — | — | block_io（输出） |
| `wakeup_times` | HASH | u32 (TID) | 起点时间 | cpu_sched |
| `sched_events` | PERF_EVENT_ARRAY | — | — | cpu_sched（输出） |
| `reclaim_starts` | HASH | u32 (TGID) | 起点时间 | mem_alloc |
| `reclaim_events` | PERF_EVENT_ARRAY | — | — | mem_alloc（输出） |
| `alloc_counts` | HASH | u32 (TGID) | `alloc_count_t` 24B | mem_alloc（计数） |
| `conn_starts` | HASH | u64 (skaddr) | `conn_start_t` 28B | tcp_connect |
| `tcp_events` | PERF_EVENT_ARRAY | — | — | tcp_connect（输出） |
| `conn_fail_counts` | HASH | u32 (TGID) | `conn_fail_count_t` 24B | tcp_connect（计数） |

HASH map 的 max_entries 各 10240（PERF_EVENT_ARRAY 按 CPU 数分配，无 max_entries）。`conn_start_t` 是纯内核 map 值，Go 从不读它——它存 `{start_ns, pid, comm}` 供 ESTABLISHED 分支用。

## Go 侧镜像（`daemon/pkg/{diskio,cpusched,memalloc,tcpconn}/probe.go`）

每个探针包内部有一个私有 struct 对应 C 事件，加一个硬编码的 `rawEventSize`：

| 包 | Go 镜像 | rawEventSize | 对齐 C |
|----|---------|--------------|--------|
| diskio | `ioEvent{Pid, Sector, LatencyNs, Comm [16]byte}` | 36 | io_event_t |
| cpusched | `schedEvent{Pid, Cpu, LatencyNs, Comm [16]byte}` | 32 | sched_event_t |
| memalloc | `memEvent{Pid, Cpu, LatencyNs, Comm [16]byte}` | 32 | mem_event_t |
| tcpconn | `netEvent{Pid, Cpu, LatencyNs, Comm [16]byte, Dport, Family uint16, Daddr [16]byte}` | 52 | net_event_t |

计数器值镜像（也是 Go 私有 struct，与 C 的 24 字节对齐）：

| 包 | Go 镜像 | 说明 |
|----|---------|------|
| memalloc | `allocCountValue{Count uint64, Comm [16]byte}` | `AggregateCounters()` 读后删 `alloc_counts` |
| tcpconn | `connFailCountValue{Count uint64, Comm [16]byte}` | `AggregateCounters()` 读后删 `conn_fail_counts` |

Go 解析用 `binary.LittleEndian`（x86-64 小端）。`Parse` 带越界 guard，`Aggregate` 按上面的分组键聚合：IO/内存按 TGID、CPU 按 TID、网络按 `targetKey{pid, family, daddr [16]byte, dport}`。网络结果排序：先按 family、IPv4 按地址数值、IPv6 按 `bytes.Compare` 128 位字节序，保证同一数据每次输出的行顺序确定（表渲染与测试断言都依赖这一点）。

## proto 消息（`daemon/api/agent.proto`）

服务：`Metrics.StreamMetrics(StreamRequest) → stream ServerMessage`。

```
ServerMessage (oneof)
├── snapshot: MetricsSnapshot
└── alert:    Alert

MetricsSnapshot
├── timestamp_unix_ns: int64
├── disk_io:   DiskIOData  （perf 路径）
├── cpu:       CPUSchedData（perf 路径）
├── mem:       MemData     （perf 路径 + CounterProbe 合并）
└── net:       NetData     （perf 路径 + CounterProbe 合并）

DiskIOData  → repeated ProcessData    {pid, comm, p50_us, p99_us, avg_us, max_us, latency_buckets map<string,int64>}
CPUSchedData→ repeated ThreadData     （同上，语义是线程）
MemData     → repeated ProcessData reclaim + repeated ProcessAlloc {pid, comm, alloc_count}
NetData     → repeated ProcessNetConnect {pid, comm, p50_us…max_us, latency_buckets,
                                          target_addr uint32, target_family uint32,
                                          target_port uint32, target_addr_v6 bytes}
              + repeated ProcessNetFailure {pid, comm, failed_connects}

Alert { dimension, severity ("warning"|"critical"), recovered bool,
        message (预翻译中文), offenders (top-3 违规进程, 每条含 pid/comm/p99_us) }
```

要点：

- `ProcessNetConnect.target_addr` 是**主机序 IPv4**（低 32 位）；family=10 时 `target_addr_v6` 是 16 字节完整 IPv6，`target_addr` 仍填低 32 位做兼容。Python 端按 `target_family == 10 && len(target_addr_v6) == 16` 决定渲染哪个。
- `MemData`/`NetData` 各自由**两条路径**填充：perf 路径（reclaim 延迟 / 成功建连）+ CounterProbe 路径（页分配计数 / 失败计数）。daemon ticker 里按 Go 类型**合并子字段**而非覆盖（见 03）。
- 延迟字段单位全是微秒（`p50_us` 等），`latency_buckets` 的 key 是桶标签、value 是该桶内的样本数。

## Python 侧（`agent/grpc_client/subscriber.py`）

- `_history`：`collections.deque(maxlen=60)`，存**解包后的 `MetricsSnapshot`**（不是 `ServerMessage` 信封——否则 `get_formatted_net` 的回扫会拿不到 net 数据）。一条/秒 → 60 秒滑动窗口。
- `_alerts`：`deque(maxlen=20)`，存最近告警。
- `get_formatted_net` 的**回扫**：`_history` 里从最新往前找「第一个真的带 `net` 字段的快照」，因为健康系统绝大多数 tick 的 net 是空的。渲染时：
  - `_format_target`：family==10 且 v6 长度 16 → `socket.inet_ntop(AF_INET6, bytes(...))` 完整地址；否则 `inet_ntoa(struct.pack(">I", addr))`，旧 daemon 时追加 `[v6低32位]` 标注。
  - 失败连接小节仅在 `failures` 非空时输出，避免健康系统被误导。

## 锁步改动清单（改 C 布局时逐项核对）

1. `ebpf/headers/common.h` 改 `struct xxx_event_t`（加 `_Static_assert(sizeof == N)`）；
2. `daemon/pkg/<dim>/probe.go` 改 Go 镜像 + `rawEventSize` + `Parse` 偏移；
3. 若新增 proto 字段：`daemon/api/agent.proto` → `make proto` 重生成 Go/Python 桩；
4. `tests/<dim>/probe_test.go` 的构造样本字节数与断言同步；
5. `tests/<dim>/object_spec_test.go` 的 map/value 大小断言同步；
6. `agent/grpc_client/subscriber.py`（若 Python 端渲染新字段）；
7. `make proto-check && make test` 收尾。

> 一句话记忆：**改 C = 改五处**（C、Go 解析、proto、两个测试文件、可能还有 Python），漏一处就是解析错位，表现为「数值对不上」而不是编译错。
