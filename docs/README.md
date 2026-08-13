# SysGent 审阅文档

本文档面向代码审阅，帮助你按主题读通 SysGent（Linux 系统诊断 agent）的代码。文档与当前 `master`/`phase6` 代码一一对应，行号以提交 `ae14bbc` 为准。

## 文档地图

| 文档 | 内容 | 适合在什么时候读 |
|------|------|------------------|
| [01-architecture.md](01-architecture.md) | 三层架构与目录树：每个文件/包负责什么 | 第一次翻代码，先建立全局图 |
| [02-data-structures.md](02-data-structures.md) | 全部关键数据结构：C 事件结构布局、Go 镜像、proto 消息、Python 对象、分组键与字节序约定 | 想读懂「事件长什么样、怎么在 C↔Go↔proto 之间传递」时 |
| [03-data-flow.md](03-data-flow.md) | 端到端数据流：perf 路径、CounterProbe 路径、主动告警路径，三条时序图 | 追一条事件从内核到用户终端的完整旅程时 |
| [04-workflow.md](04-workflow.md) | 开发工作流：构建/运行/测试/加新探针/开发约定 | 要动手改代码或跑起来时 |
| [05-dependencies.md](05-dependencies.md) | 依赖库前提与作用：系统工具、Go/Python 三方库各司何职 | 想知道"为什么用这个库、缺了会怎样"时 |

## 一句话总览

```
内核 eBPF 探针(C, clang) ──perf ring──▶ Go daemon(聚合 + gRPC) ──server-streaming──▶ Python agent(LLM 诊断)
   4 个探针: IO/CPU/内存/网络        metricsServer + Detector        subscriber + tool-calling REPL
```

- **eBPF 层**（C）：用 tracepoint 捕获内核事件，成对计时（issue/complete、wakeup/switch、reclaim begin/end、SYN_SENT→ESTABLISHED），超高频的计数（页分配、失败建连）在内核 map 里就地累加，不走 perf ring。
- **daemon 层**（Go）：加载并附加 eBPF，读 perf ring，每秒聚合一次成 `MetricsSnapshot`，通过 gRPC 服务端流式推送；同时对每个快照跑一个异常检测器，在「正常↔异常」转换点主动广播中文告警。
- **agent 层**（Python）：gRPC 订阅快照与告警，维护 60 秒滑动窗口，向 OpenAI 兼容的 LLM 暴露 4 个查询工具，输出中文诊断。

## 阅读建议

1. 先读 01 建立目录认知 → 02 把「数据形状」刻进脑子（字节序、offset、分组键是审阅重点，很多 bug 都出在这里）。
2. 读 03 时对照 `daemon/cmd/main.go` 的 ticker goroutine（`main.go:423-543`）——那是整个系统的"心跳"，所有数据路径都在那里汇合。
3. 审阅新代码时保持一个习惯：**任何改动 C 结构体布局的地方，都要检查 Go 解析（`rawEventSize` + offsets）、proto 字段、object_spec 测试三者是否同步**（见 02 的"C↔Go↔proto 锁步"）。

## 相关顶层文档

- `CLAUDE.md` — 项目总纲（数据流总览、设计约束、Phase 状态）。与本文档 02/03 内容互补，本文档更细、面向逐行审阅。
- `plan.md` — 每个 Phase 的落地记录与遗留限制。
- `README.md` — 快速上手。
