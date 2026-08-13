# 05 · 依赖库：前提与作用

分三层列：**系统级前提**（构建/运行环境）、**Go 依赖**、**Python 依赖**。每个都写清「用来干什么」和「缺了会怎样」，方便你判断哪些是真正绕不开的。

## 一、系统级前提

| 依赖 | 版本/形态 | 作用 | 缺了会怎样 |
|------|-----------|------|------------|
| Linux 内核 | ≥ 6.6，`CONFIG_DEBUG_INFO_BTF=y` | 提供 tracepoint、perf ring、BTF（cilium/ebpf 加载 .o 需要 BTF 元数据） | 无 BTF → daemon 启动即拒绝加载（loader 无条件检查） |
| `clang` | 任意新版本 | 把 C 探针编译成 BPF 字节码（`-target bpf`） | `make build-ebpf` 失败，无 .o 可加载 |
| `linux-libc-dev` | 发行版包 | 提供 `bpf_helpers.h` 之外的内核头（tracepoint 相关） | 编译 C 探针缺头文件 |
| Go | 1.26+ | 编译 daemon | `make build-daemon` 失败 |
| `protoc` + `protoc-gen-go` + `protoc-gen-go-grpc` | 与 Go 版本匹配 | 从 `agent.proto` 生成 Go/Python gRPC 桩 | 仅在 `make proto` 时需要；不装则无法重生成桩（已提交的桩仍可用） |
| `uv` | 任意 | Python 依赖管理与运行入口 | `make build-agent`/`make run-agent` 不可用 |
| root（sudo） | — | 附加 eBPF 探针需要 CAP_BPF | `make run-daemon` 失败 |
| BTF 内核可加载的 eBPF | — | 见「cilium/ebpf」 | — |

**不需要 libbpf-dev**：项目 vendored 了一份最小 `bpf_helpers.h`（`ebpf/headers/`），只声明 ~8 个 helper 与 `SEC`/`__uint` 宏，避免 libbpf 依赖。

## 二、Go 依赖（`go.mod`）

### 直接依赖

| 库 | 版本 | 作用 | 缺了会怎样 |
|----|------|------|------------|
| `github.com/cilium/ebpf` | v0.21.0 | eBPF 全家桶：`ebpf.NewCollection` 加载 .o、`link.Tracepoint` 附加程序、`perf.Reader` 读 ring、`ebpf.LoadCollectionSpec` 解析 BTF（object_spec 测试靠它，无需 root） | 项目核心不可用——eBPF 生命周期全靠它 |
| `google.golang.org/grpc` | v1.81.1 | gRPC server（`StreamMetrics` 服务端流式）+ keepalive 参数 + `bufconn`（测试里起内存 server） | 第二层到第三层的传输通道没了 |
| `google.golang.org/protobuf` | v1.36.11 | 生成的 `.pb.go` 消息类型的运行时（oneof、字段反射） | 桩无法运行 |

### 间接依赖（不直接 import，由上面传递）

| 库 | 作用 |
|----|------|
| `golang.org/x/sys` | cilium/ebpf 调用 `unix` 系系统调用（perf 事件 fd、mmap ring） |
| `golang.org/x/net` | grpc 的 HTTP/2 传输实现 |
| `golang.org/x/text` | grpc 依赖的字符集处理 |
| `google.golang.org/genproto/googleapis/rpc` | gRPC 状态码等标准 proto 定义 |

## 三、Python 依赖

### 运行时（`agent/requirements.txt`）

| 库 | 版本 | 作用 | 缺了会怎样 |
|----|------|------|------------|
| `grpcio` | ≥1.62.0 | Python 端 gRPC channel/stub，消费服务端流式 `StreamMetrics`；keepalive 选项（`grpc.keepalive_time_ms` 等）依赖它 | agent 无法订阅 |
| `grpcio-tools` | ≥1.62.0 | `make proto` 时从 `.proto` 生成 `agent_pb2*.py` | 仅在重生成桩时需要 |
| `protobuf` | ≥4.25.0 | 生成的 `*_pb2.py` 运行时（`HasField`/oneof 解包） | 桩无法运行 |
| `openai` | ≥1.0.0 | OpenAI 兼容客户端：`chat.completions.create` + tool-calling + `timeout` 控制 | REPL 无法对话 |
| `python-dotenv` | ≥1.0.0 | 从仓库根 `.env` 加载 `OPENAI_API_KEY` 等 | 只能手设环境变量 |

### 开发（`agent/requirements-dev.txt`）

| 库 | 版本 | 作用 |
|----|------|------|
| `pytest` | ≥7.0 | agent 侧单测框架（`agent/tests/`：formatters/tools/run_diagnosis/reconnect） |

## 四、一张"谁在用谁"的对照

| 库 | 使用点 |
|----|--------|
| cilium/ebpf | `daemon/pkg/loader/loader.go`、`pkg/{diskio,cpusched,memalloc,tcpconn}/probe.go`、`tests/*/object_spec_test.go` |
| grpc-go | `daemon/cmd/main.go`（server + keepalive）、`cmd/main_test.go`（bufconn） |
| protobuf-go | `daemon/api/gen/*.pb.go`（生成代码） |
| grpcio / grpcio-tools | `agent/grpc_client/subscriber.py`、`make proto` |
| openai | `agent/main.py`（`build_openai_client` + tool-calling 循环） |
| python-dotenv | `agent/main.py` 启动时加载 `.env` |
| pytest | `agent/tests/` |
| clang / linux-libc-dev | `Makefile` 的 `build-ebpf` |
| protoc 全家 | `Makefile` 的 `proto` |
