# 04 · 开发工作流

## 前置

- Linux 内核 ≥ 6.6，开启 BTF：`/sys/kernel/btf/vmlinux` 存在（`CONFIG_DEBUG_INFO_BTF=y`）。eBPF 程序需要 root。
- 工具链：`clang`（编译 .o）、Go 1.26+、`protoc` + `protoc-gen-go` + `protoc-gen-go-grpc`（仅改 proto 时需要）、`uv`（Python）。
- `linux-libc-dev`（提供 tracepoint 相关头文件）。**不需要 libbpf-dev**——项目 vendored 了一份最小 `bpf_helpers.h`。
- 复制 `.env.example` → `.env` 填 API Key。`.env` 已 gitignore，永不提交。

## 构建

```bash
make build            # 全量：ebpf .o + daemon 二进制 + Python 依赖
make build-ebpf       # clang → ebpf/probes/*.o（-O2 -target bpf -g）
make build-daemon     # go build → bin/daemon
make build-agent      # uv pip install（读 agent/requirements.txt）
make proto            # 重新生成 gRPC 桩（改了 daemon/api/agent.proto 之后必须）
make proto-check      # 重新生成并 diff，保证提交的桩与 proto 零漂移
```

构建产物：`ebpf/probes/*.o`、`bin/daemon`。全部 `make clean` 可清掉。

## 运行（两个终端）

```bash
# 终端 1：daemon（内部 sudo，需要 root；监听 :50051）
make run-daemon

# 终端 2：agent（交互式 REPL，需要 .env 里配好 LLM）
make run-agent
```

REPL 命令：`exit`（退出，会调 subscriber.stop 干净收尾）、`reset`（清历史）、`status`（daemon 连接状态）。`DEBUG=1` 可追踪 LLM tool-call 请求。

daemon 接受一个可选位置参数 `[grpc_port]`（默认 `:50051`）。四个探针的对象文件路径由各自包内常量决定（`diskio`→`ebpf/probes/block_io.o`、`cpusched`→`cpu_sched.o`、`memalloc`→`mem_alloc.o`、`tcpconn`→`tcp_connect.o`），`make run-daemon` 即 `sudo ./bin/daemon` 一次加载全部四个。启动时任一探针加载失败，该维度降级，daemon 不退出；日志会列出失败原因。

## 测试（本地门禁，无 CI）

```bash
make test             # = test-go + test-py
make test-go          # 先 build-ebpf（object_spec 测试要解析 .o），再 go test ./...
make test-go-race     # 同上，加 -race
make test-py          # uv pip install -r agent/requirements-dev.txt; pytest agent/tests
make lint             # go vet + gofmt 检查（daemon/ 和 tests/）
make cover            # Go 覆盖率报告
```

单跑某个测试：

```bash
go test ./daemon/pkg/metrics/ -run TestComputePercentiles_Empty -v
go test ./tests/tcpconn/ -v
```

## 给系统加一个新维度（探针扩展清单）

新探针 = 六个环节，环环相扣：

1. **eBPF C 探针**：`ebpf/probes/<dim>.c`。成对计时（HASH 记起点 + PERF_EVENT_ARRAY 输出），或就地计数（CounterProbe 模式）。事件结构加进 `ebpf/headers/common.h`（packed + `_Static_assert`）。
2. **Go 探针包**：`daemon/pkg/<dim>/probe.go`，实现 `probe.Probe`（Name/ObjectPath/EventsMapName/Load/Unload/EventSize/Parse/Aggregate/NewReader）；如果走内核计数，再实现 `probe.CounterProbe`（`AggregateCounters`）。`rawEventSize` 与 `Parse` 偏移跟着 C 结构走。
3. **proto**：`daemon/api/agent.proto` 加维度消息 + 挂到 `MetricsSnapshot` → `make proto` 重生成 Go/Python 桩 → `make proto-check` 确认零漂移。
4. **daemon 编排**：`daemon/cmd/main.go` 里建一个 `probeRunner`，在 ticker 的类型路由 `switch` 里加分支。**地图名字耦合**：`main.go` 用 `coll.Maps[r.Probe.EventsMapName()]` 解析事件 map——改名 C map 必须同步改该包里的常量。
5. **测试**：`tests/<dim>/probe_test.go`（手工样本喂 Parse/Aggregate）+ `object_spec_test.go`（C↔Go 锁步守护）。go vet + gofmt 通过。
6. **agent 侧**：`agent/tools/<dim>_tools.py` 加 tool schema + 执行函数；`agent/grpc_client/subscriber.py` 加 `get_formatted_<dim>`；`agent/prompts/system_prompt.txt` 补数据来源说明与方法论。

改完跑 `make proto-check && make test && make lint` 收尾。

## 开发约定

- **无 CI**：项目决策，所有门禁就是本地 `make test`/`make lint`/`make proto-check`。提交前跑全。
- **提交署名**：统一 `S1mpleWind <ivonjiao@gmail.com>`（不把 AI 助手列为 contributor）。
- **分支约定**：开发在 `master`；phase 分支（`phase6`、…）是指针型检查点——`git branch -f phase6 master && git push origin phase6` 快进，不在独立分支上提交。
- **`.env` 永不提交**：含 API Key，gitignore。示例在 `.env.example`。
- **锁步意识**：任何动 C 结构体布局的改动，对照 02 的清单逐项改（C / Go 解析 / proto / 两个测试文件 / 可能还有 Python）。
- **单元链**：内核纳秒 → Go 微秒 → proto 微秒。加字段时保持这个链条一致。
- **生成桩已提交**：`daemon/api/gen/*.pb.go` 和 `agent/grpc_client/*_pb2*.py` 都是仓库内文件，`make clean` 会删、`make proto` 会重生成。不要在生成的桩里手改。
