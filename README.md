# SysGent (LNAA)

持续感知的 Linux 系统诊断代理。通过 eBPF 内核探针捕获纳秒级块 I/O / CPU 调度 / 内存压力 / TCP 建连事件，由 Go 守护进程聚合后经 gRPC 推送给 Python LLM 代理，输出中文自然语言诊断。

```
内核 tracepoint (block_rq_issue/complete, sched_wakeup/switch,
               mm_vmscan_direct_reclaim, mm_page_alloc,
               sock/inet_sock_set_state)
  → eBPF 探针配对计时，经 perf ring 推送原始事件（内存页分配走内核 map 计数）
  → Go daemon 按维度聚合 (P50/P99/avg/max + 延迟分桶)，检测异常并推送告警
  → gRPC 服务端流式推送 ServerMessage（snapshot | alert，默认 1s）
  → Python 代理维护 60s 滑窗，LLM 调用 4 个查询工具给出中文诊断
```

## 架构

三层，各自独立目录：

| 层 | 目录 | 说明 |
|---|---|---|
| eBPF 探针 | `ebpf/` | C 编写，clang 编译。四个探针配对计时 block I/O、CPU 调度队列延迟、直接回收、TCP 建连；内存页分配与连接失败计数在内核 map 就地累加 |
| Go 守护进程 | `daemon/` | 聚合 + 告警检测 + gRPC 服务端。`cmd/main.go` 加载探针、每 1s 聚合、`StreamMetrics` 服务端流式推送 |
| Python 代理 | `agent/` | LLM 诊断代理。订阅 gRPC 流，维护 60s 滑窗，通过 function-calling 调用 4 个查询工具 |

数据维度：

- **IO 延迟**：`query_io_latency_histogram`
- **CPU 调度延迟**（wakeup→run 排队）：`query_cpu_sched_latency`
- **内存压力**（直接回收延迟 + 页分配计数）：`query_mem_pressure`
- **网络连接**（TCP 建连延迟 + 失败建连计数，按进程 × 目标地址分组）：`query_net_connect_latency`

守护进程内置异常检测器：每个维度超过阈值（P99 延迟 + 最小样本数）即判定异常，仅在正常↔异常状态切换时推送告警。严重告警（P99 超过临界阈值）标注 `critical` 并带「⚠️ 严重」前缀。代理收到告警后打印横幅，并默认自动运行一次诊断（`ALERT_AUTO_DIAGNOSE=false` 可关闭）。

## 前置依赖

- Linux 内核 ≥ 6.6，开启 BTF（`/sys/kernel/btf/vmlinux`，`CONFIG_DEBUG_INFO_BTF=y`）
- 工具链：clang、Go 1.26+、protoc + protoc-gen-go + protoc-gen-go-grpc、uv
- eBPF 加载与探针挂载需要 root

## 快速开始

```bash
# 1. 安装依赖（.env）
cp .env.example .env
#    编辑 .env 填入 OPENAI_API_KEY（兼容任意 OpenAI 兼容端点，默认 DeepSeek）

# 2. 构建（eBPF .o + Go 二进制 + Python 依赖）
make build

# 3. 运行（需要两个终端）
make run-daemon    # sudo 内部加载 eBPF，监听 :50051
make run-agent     # 交互式 REPL，需要 LLM API key
```

REPL 内输入 `exit` 退出、`reset` 清空历史、`status` 查看与守护进程的连接状态。

## 测试

```bash
make test          # Go（含 eBPF 对象规格测试）+ Python pytest 全量
make test-go       # Go 测试（依赖 build-ebpf）
make test-go-race  # Go 测试 + -race
make test-py       # Python pytest（agent/tests）
make lint          # go vet + gofmt 检查
make cover         # Go 覆盖率报告
make proto-check   # 重新生成 gRPC 桩并校验与已提交的一致（零漂移）
```

Go 测试分两块：`tests/`（外部包，含 C↔Go 对象规格耦合测试，需要真实 `.o`）与 `daemon/cmd/main_test.go`（metricsServer 单测 + bufconn 内存 gRPC 集成测试）。

## 关键命令

```bash
make build-ebpf      # clang → ebpf/probes/*.o
make build-daemon    # go build → bin/daemon
make build-agent     # uv pip install 到 .venv
make proto           # 修改 daemon/api/agent.proto 后重新生成 Go + Python 桩
make clean           # 清理二进制、.o、桩、__pycache__
```

## 已知限制

- IPv6 目标地址完整保留（16 字节网络序，agent 以 `inet_ntop` 渲染完整 128 位）
- 页分配 / 连接失败计数为窗口内实测、量级参考（递增原子，但内核 map 读后删与累加并发，数值略偏低）
- GPU 训练监控暂未纳入（项目方向显式推迟）
