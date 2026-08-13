# 03 · 数据流

端到端数据流分成**三条路径**，都在 `daemon/cmd/main.go` 的 1 秒 ticker（`main.go:423-543`）汇合。先给全貌，再逐条拆。

```
                              ┌────────────── 第二层：daemon（Go）──────────────┐
内核 tracepoint（eBPF, C）      │                                                 │
  block_rq_issue/complete   ──▶│ perf ring ──▶ runReader（每探针一个 goroutine）──▶ 事件缓冲
  sched_wakeup/switch       ──▶│                (main.go:94, 402)                 │
  mm_vmscan_reclaim_*       ──▶│                    ↓ 每秒 swap 一次               │
  inet_sock_set_state       ──▶│              Aggregate() → proto                │
                              │                    ↓                              │
  页分配 / 失败建连计数        ──▶│ 内核 map ──▶ AggregateCounters()（每 tick 读后删）│
  （内核就地累加，不走 ring）    │                    ↓                              │
                              │   ┌── 合并子字段，组装 MetricsSnapshot ──┐          │
                              │   └───────── SetSnapshot(snap) ─────────┘          │
                              │                    ↓                              │
                              │   Detector.Evaluate(snap) → 转换点告警              │
                              │                    ↓ Broadcast                    │
                              │   StreamMetrics 每客户端流：oneof(snapshot|alert)    │
                              └──────────────────────┼──────────────────────────┘
                                                     │ gRPC server-streaming（~1s/帧）
                                                     ▼
                            ┌────────────── 第三层：agent（Python）──────────────┐
                            │ _receive 线程解包 oneof                             │
                            │   snapshot ─▶ 60s 滑动窗口 _history                 │
                            │   alert    ─▶ _alerts deque ─▶ on_alert 回调        │
                            │ 用户提问 ─▶ LLM tool-calling ─▶ 4 个查询工具          │
                            │ 告警 ─▶ handle_alert（单飞）─▶ 自动诊断              │
                            └──────────────────────────────────────────────────┘
```

## 路径一：perf 路径（延迟事件）

以 IO 为例，另外三个探针同构。

1. **内核侧**：`block_rq_issue` 把 `(dev<<32)|sector` 记进 `start_times`（存纳秒时间戳）；`block_rq_complete` 查 map 算 `now - start`，填 `io_event_t`（36B）经 `bpf_perf_event_output` 推入 `io_events` ring，再删 map 项。两个 tracepoint 事件之间最多差几个微秒，map 会超时残留（容量 10240 兜底）。
2. **Go reader**：每个启用的探针一个 `runReader` goroutine（main.go:402），`perf.Reader.Read()` 循环把原始字节追加到该探针的事件缓冲 `r.buffer`。读错误连续 10 次才退避（100ms→1s，成功即清零）；缓冲上限 `maxBufferedEvents = 100_000`，超限丢新事件并节流打日志；缓冲区在锁内 swap，reader 与 ticker 不互相阻塞。
3. **ticker 聚合**（每秒）：对每个启用的 runner，锁内把缓冲换出、`Aggregate(events)` 按分组键算出 `ProcessData`/`ThreadData` 等 + 分桶直方图 → 按 **Go 类型路由**到 `MetricsSnapshot` 的对应字段（`switch m := msg.(type)`）。没有事件就不填该维度（nil），由客户端判空。
4. `srv.SetSnapshot(snap)` 把快照发布给所有注册的流。

## 路径二：CounterProbe 路径（内核计数）

页分配（kmem/mm_page_alloc 太热，不能过 ring）和失败建连（softirq 上下文读不到当前任务）走这条：

1. **内核侧**：事件在 BPF 里就地 `__sync_fetch_and_add` 累加，TGID → `{count, comm}`（24B map 值）。comm 在 SYN_SENT/分配发生时抓进 map。
2. **ticker 合并**：每 tick 对实现 `probe.CounterProbe` 的探针调 `AggregateCounters()`（读后删内核 map），返回 `*pb.MemData`/`*pb.NetData`，**与 perf 路径的结果合并子字段**而非覆盖——所以一次快照里 `NetData.Connects`（成功建连）和 `NetData.Failures`（失败计数）可以同时出现，即使 perf 路径这一秒没产出事件，计数仍会流动。
3. `AggregateCounters` 是读后删，与内核的「读后再自增」存在竞态 → **计数是量级参考，不是精确值**（文档化限制，见 02）。

## 路径三：主动告警路径（daemon → agent，无需用户提问）

1. ticker 组装好快照后，对**每个快照**（不只异常时）跑 `detector.Evaluate(snap)`（`daemon/pkg/alerting/detector.go`）。
2. Evaluate 每个维度独立判定：该维度「是否异常」= 有进程的 P99 超过该维度 `ThresholdUs` 且该维度样本数 ≥ `MinSamples`。只有 **normal→anomalous** 与 **anomalous→normal** 两个转换点才产出告警（持续异常被去抖，不发重复告警）。
3. 告警按**最差进程**（P99 最高的违规进程）定级：超过 `CriticalThresholdUs` → `critical`（中文消息前缀「⚠️ 严重：」），否则 `warning`；恢复告警恒为 `warning`。消息是**预翻译好的中文**，附 top-3 违规进程。
4. `srv.Broadcast(a)` 非阻塞地把告警塞进每个订阅者的 channel（容量 16，慢消费者丢弃新告警）；`StreamMetrics` 从自己的 channel 读到告警就包装成 `ServerMessage_Alert` 推给该客户端。
5. **agent 端**：`_receive` 解包到 alert → 追加 `_alerts` deque → 回调 `on_alert`（回调异常被隔离，不影响流）。
6. `handle_alert`（agent/main.py）：跳过 recovered 告警；打印 `🔔 SysGent 主动告警` 横幅；若 `ALERT_AUTO_DIAGNOSE` 开启（默认），在**单飞锁**（`_alert_diagnosis_lock`）保护下起后台 `run_diagnosis`，传**全新**的 `[system, user]` 消息列表——自动诊断不污染交互对话的多轮上下文。

## gRPC 流：`StreamMetrics` 的逐客户端节奏

- 服务端流式，每个客户端一个 handler（main.go:224）。注册订阅者（id → `chan *pb.Alert`，容量 16）。
- **首帧立即发**，之后按客户端请求的 `interval_ms`（默认 1000）发。
- 每秒推送 `ServerMessage`（oneof）：本秒有快照就发 `snapshot`；期间订阅 channel 收到告警就发 `alert`——两者由 `select` 公平调度，告警**随到随发**，不用排队等下一秒；**快照为空也包一层 `ServerMessage_Snapshot`** 发出去——这是刻意的设计，保证客户端 `HasField('snapshot')` 契约成立，不会把"无数据"当成"流死了"。
- 帧的发送非阻塞：发送失败就把订阅者卸载（客户端慢 → 不阻塞其他客户端）。

## 健壮性相关的关键时序

| 场景 | 机制 | 参数 |
|------|------|------|
| 探针加载失败 | 该维度降级（`enabled=false`），daemon 继续跑 | 每个 runner 独立判定 |
| perf 持续读错误 | reader 退避，避免 tight spin | 连续 10 次 → sleep 100ms→1s |
| 事件洪水 | 有界缓冲，丢新保旧 | 上限 100,000 |
| 单 tick 聚合 panic | tick 级 recover，下一个 tick 照跑 | — |
| gRPC 挂死客户端 | server keepalive 断开 | 30s ping / 10s 超时；强制策略 MinTime 5s |
| 客户端断线 | 服务端自动卸载订阅 | 发送失败即 unregister |
| agent 端 gRPC 断线 | 指数退避重连 | 2s→30s 上限 |
| daemon 存活但停发 | agent 陈旧流 watchdog 换通道 | 20s 无消息 → `_replace_channel` |
| LLM 端点挂死 | OpenAI client timeout | 默认 60s（`LLM_TIMEOUT` 可配） |
| SIGTERM/SIGINT | 优雅关闭：置 shutdown 标志 → GracefulStop（5s 超时强制） | — |

## Python 订阅侧的完整时间线

```
start_streaming → 建 channel + stub（带 keepalive：10s ping / 5s 超时）
  → _receive 后台线程 for msg in stub.StreamMetrics(...)
    → 解包 oneof
       snapshot → _history.append（60s 窗口）
       alert    → _alerts.append + on_alert 回调（锁外调用，异常隔离）
  → 流抛错 → 指数退避重连（2s→30s），期间 is_connected=False
  → 20s 无任何消息（daemon 挂死但连接存活）→ watchdog 线程 _replace_channel：
     锁内换 channel+stub、置 _connected=False；锁外 close 旧 channel 解除阻塞
     → 自动走既有重连循环
```

用户提问的路径：REPL 把共享 `messages` 传给 `run_diagnosis` → LLM 最多 3 轮 tool-calling → 每轮按需调用 `query_io_latency_histogram` 等 4 个工具之一（工具从 subscriber 的 60s 窗口取最新格式化数据）→ 结果写回 `messages` → 最终自然语言中文诊断。
