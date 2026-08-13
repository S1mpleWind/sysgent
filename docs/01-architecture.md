# 01 · 代码结构

SysGent 是三层架构，每层一个独立目录：`ebpf/`（内核探针，C）、`daemon/`（聚合与 gRPC，Go）、`agent/`（LLM 诊断，Python）。测试放在顶层 `tests/`（Go 外部测试包）。

## 完整目录树

```
sysgent/
├── Makefile                        # 构建/运行/测试/生成桩 的单一入口
├── go.mod                          # Go 模块 github.com/S1mpleWind/sysgent (Go 1.26.4)
├── .env.example                    # 复制为 .env 后填写 API Key（.env 已 gitignore）
├── plan.md                         # 每个 Phase 的落地记录与遗留限制
├── README.md                       # 快速上手
│
├── ebpf/                           # ── 第一层：内核探针（C，clang 编译）──
│   ├── probes/
│   │   ├── block_io.c              # IO 延迟：block_rq_issue/complete 成对计时
│   │   ├── cpu_sched.c             # CPU 调度延迟：sched_wakeup/switch 成对计时
│   │   ├── mem_alloc.c             # 内存：reclaim begin/end 成对计时 + 页分配计数
│   │   └── tcp_connect.c           # 网络：SYN_SENT→ESTABLISHED 建连计时 + 失败计数
│   └── headers/
│       ├── common.h                # 全部事件结构体（C 侧唯一真相源）
│       └── bpf_helpers.h           # 极简 vendored libbpf 子集（SEC/__uint/辅助函数声明）
│
├── daemon/                         # ── 第二层：聚合 + gRPC（Go）──
│   ├── api/
│   │   ├── agent.proto             # gRPC 服务与消息定义（proto3）
│   │   └── gen/                    # 生成的 Go 桩（已提交，make proto 重生成）
│   ├── cmd/
│   │   ├── main.go                 # 入口：加载探针、perf reader、ticker、gRPC、优雅关闭
│   │   └── main_test.go            # metricsServer 单测 + bufconn 集成测试
│   └── pkg/
│       ├── probe/probe.go          # Probe / CounterProbe 接口（探针插拔契约）
│       ├── loader/loader.go        # 加载/卸载 .o，附加 tracepoint，BTF 检查
│       ├── diskio/probe.go         # IO 探针实现（加载/解析/聚合）
│       ├── cpusched/probe.go       # CPU 调度探针实现
│       ├── memalloc/probe.go       # 内存探针实现（+ CounterProbe：页分配计数）
│       ├── tcpconn/probe.go        # 网络探针实现（+ CounterProbe：失败建连计数）
│       ├── alerting/detector.go    # 主动异常检测器（分级/去抖/中文告警）
│       └── metrics/histogram.go    # P50/P99 计算 + 各维度延迟分桶
│
├── agent/                          # ── 第三层：LLM 诊断 agent（Python）──
│   ├── main.py                     # REPL 入口：订阅 + tool-calling 循环 + 告警自动诊断
│   ├── grpc_client/
│   │   ├── subscriber.py           # IOMetricsSubscriber：接收/重连/格式化/告警回调
│   │   ├── agent_pb2.py            # 生成的 proto Python 桩（已提交）
│   │   └── agent_pb2_grpc.py
│   ├── tools/
│   │   ├── io_tools.py             # query_io_latency_histogram schema + 执行
│   │   ├── cpu_tools.py            # query_cpu_sched_latency
│   │   ├── mem_tools.py            # query_mem_pressure
│   │   ├── net_tools.py            # query_net_connect_latency
│   │   └── __init__.py             # 统一导出 4 组 schema 与执行函数
│   ├── prompts/system_prompt.txt   # 中文系统提示词（诊断方法论 + 工具使用约束）
│   ├── requirements.txt            # 运行时依赖
│   ├── requirements-dev.txt        # 开发依赖（pytest）
│   └── tests/                      # pytest：subscriber/tools/run_diagnosis/reconnect
│
├── tests/                          # ── Go 外部测试（每个探针一个包）──
│   ├── diskio/  cpusched/  memalloc/  tcpconn/
│   │   ├── probe_test.go           # 解析/聚合/排序/构建 proto 的单测
│   │   └── object_spec_test.go     # 解析编译好的 .o，校验 C↔Go 的 map/结构耦合
│   ├── metrics/                    # ComputePercentiles + 分桶单测
│   └── alerting/                   # 异常检测/分级/去抖单测
│
└── scripts/
    └── fix_proto_imports.py        # make proto 后把 Python 桩 import 改成绝对路径
```

## 第一层 `ebpf/`：每个探针的结构

四个探针共享同一个骨架：

1. **手动定义 tracepoint 上下文**（`struct xxx_ctx`，packed）——项目刻意不用 `vmlinux.h`，而是对照 `/sys/kernel/tracing/events/.../format` 手写布局，并注释了每个字段的 offset。
2. **两张 map**：
   - 一个 `BPF_MAP_TYPE_HASH` 记"在途事件"的起始时间（成对计时的起点），key 因探针而异（见 02）；
   - 一个 `BPF_MAP_TYPE_PERF_EVENT_ARRAY`（`*_events`）把完成的 `*_event_t` 推出 perf ring。
3. **两个/三个 `SEC("tracepoint/...")` 程序**：入口记录起始，出口计算耗时、填充事件、`bpf_perf_event_output`。

例外：`mem_alloc.c` 和 `tcp_connect.c` 各有第三个程序/分支负责**内核就地计数**（`alloc_counts`、`conn_fail_counts` HASH map），因为页分配和软中断里的失败建连不适合过 perf ring。

## 第二层 `daemon/`：职责划分

- **`cmd/main.go` 是唯一的编排者**，核心是三个并发单元（见 03）：
  - `probeRunner` 结构：一个探针实例的运行态（集合、reader、事件缓冲、降级标记 `enabled`）；
  - `runReader`：perf reader 事件循环（main.go:94）；
  - `metricsServer`：`SetSnapshot` / `register` / `unregister` / `Broadcast` / `StreamMetrics`（main.go:159-294）；
  - ticker goroutine（main.go:423-543）：每秒聚合 → `SetSnapshot` → `Detector.Evaluate` → `Broadcast`。
- **`pkg/probe/probe.go`**：`Probe` 接口（Name/ObjectPath/EventsMapName/Load/Unload/EventSize/Parse/Aggregate/NewReader）+ 可选 `CounterProbe`（`AggregateCounters`）。**加新探针 = 写一个实现这个接口的包 + 在 main() 的 runners 里加一行**。
- **`pkg/loader/loader.go`**：`Load` 校验 BTF（无条件）→ `ebpf.NewCollection` 载入 → `attachTracepoints` 遍历每个 `SEC("tracepoint/...")` 程序用 `link.Tracepoint` 附加。**不加这一步 perf ring 永远是空的**（这是本项目踩过的坑）。`Unload` 先关 links 再关 collection，防止泄漏。
- **`pkg/{diskio,cpusched,memalloc,tcpconn}/probe.go`**：各自实现 `Parse`（按固定 offset 读二进制）+ `Aggregate`（分组 + 算统计 + 产出 proto）。`memalloc`/`tcpconn` 额外实现 `AggregateCounters` 每 tick 读后删内核计数 map。
- **`pkg/alerting/detector.go`**：`Detector.Evaluate(snapshot)` 对每个维度找违规进程（P99 超阈值且有足够样本），只在状态转换点产出告警，按最差进程定 critical/warning。
- **`pkg/metrics/histogram.go`**：`ComputePercentiles`（最近秩法）+ 四个维度的分桶阈值集。

## 第三层 `agent/`：职责划分

- **`main.py`**：`main()` 读系统提示词 → 建 OpenAI 客户端 → 启动 subscriber（注册 `on_alert`）→ REPL。核心是 `run_diagnosis()`：最多 3 轮 tool-calling，把工具结果写回共享 `messages` 保持多轮上下文。`handle_alert` 在 receiver 线程上打印横幅，用**单飞锁**限制并发自动诊断。
- **`grpc_client/subscriber.py`**：`IOMetricsSubscriber` 持有 60 秒 `_history` deque + 20 条 `_alerts` deque；`_receive` 线程解包 `ServerMessage` oneof，`_format_target` 渲染 IPv4/IPv6 目标；`_replace_channel` 由陈旧流 watchdog 触发换通道。四个 `get_formatted_*` 把快照渲染成 Markdown 表。
- **`tools/*.py`**：每个维度一个 OpenAI function-calling schema（无参数）+ 一个执行函数（透传 subscriber 的格式化结果）。`__init__.py` 统一导出。
- **`prompts/system_prompt.txt`**：定位为 Linux 内核性能诊断专家，约定 CPU-bound / IO-bound / 内存受限 / 网络瓶颈的判别方法论与工具使用约束。

## 顶层 `tests/`（Go 外部测试包）

放在 `tests/` 而非源码目录内，刻意做成外部包（`package xxx_test`）——只通过公开 API 测试，防止测试直接抓内部实现。每个探针配两种测试：

- `probe_test.go`：手工构造二进制样本喂给 `Parse`/`Aggregate`，断言解析字段、分组、排序、proto 输出；
- `object_spec_test.go`：**用 `ebpf.LoadCollectionSpec` 解析编译好的 `.o`**（不需要 root），校验 map 的类型/key 大小/value 大小/max_entries 与 Go 包里的常量一致——这是 C↔Go 契约的"编译期"守护。

`daemon/cmd/main_test.go`（package main）：订阅注册表单测（非阻塞广播、反注册不 panic）+ 用 `bufconn` 起内存 gRPC server 测 `StreamMetrics` 的完整行为。
