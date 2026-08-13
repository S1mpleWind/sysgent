# LNAA (Linux Native AI Agent) - 项目规划

## 一、项目愿景：构建操作系统的原生智能层

### 核心问题
当前操作系统缺少一个「理解层」——一个能回答"现在系统在做什么？为什么？"的组件。

- **传统操作系统**：硬件 → 内核资源管理 → 用户态进程（缺少理解层）
- **我们的方案**：硬件 → 内核资源管理 → 用户态进程，中间通过 eBPF tracepoint 捕获内核事件流 → Go Daemon 聚合 → LLM Agent 理解并输出诊断

### 终极目标
使 Agent 成为操作系统的原生神经网络——持续感知系统状态，主动理解系统行为，而不是被动等待用户提问才去查数据。

---

## 二、与市面上通用 Agent 的区别

| 维度 | 通用 Tool-call Agent | 持续感知型 Agent（本方案） |
|------|---------------------|---------------------------|
| **数据获取时机** | 回答问题时才去查 | 数据持续流入，永不中断 |
| **数据格式** | 文本（需要 LLM 解析） | 结构化（protocol buffer，预定义 schema） |
| **数据来源** | 解析 `ps`、`iostat` 等命令的文本输出 | 直接从 eBPF map 读取结构化二进制数据 |
| **时间跨度** | 每次独立查询（快照） | 维护一个时间窗口（如最近 60 秒的数据全景） |
| **对系统的了解** | 仅知道调用命令时的瞬间状态 | 知道系统状态的连续演化过程 |
| **感知精度** | 秒级（命令输出频率受限） | 纳秒级（eBPF 在内核态捕获时间戳） |
| **安全模型** | 通常以 root 运行任意命令 | 只读观测，BPF 验证器保证不修改内核 |
| **开销** | 每次查询 fork 进程，有额外开销 | eBPF 探针开销通常 < 1% CPU |

### 类比
- **通用 Agent** = 医生看病人的主诉，靠经验推断
- **持续感知型 Agent** = 医生直接看病人的 CT 扫描片，靠客观数据

---

## 三、持续感知 Agent 架构

### 感知层（eBPF 探针矩阵 - 多维度扩展）

```
磁盘 IO 延迟    ← Phase 1 (block_rq_issue / block_rq_complete)
CPU 调度延迟    ← Phase 2 (sched_switch / sched_wakeup)
内存压力       ← Phase 3 (mm_vmscan_direct_reclaim_begin/end + kmem:mm_page_alloc)
网络延迟       ← Phase 4 ✅ (sock:inet_sock_set_state，TCP 建连延迟)
文件系统操作    ← Phase 4+ (ext4/ext4_* / f2fs/f2fs_*)
锁竞争         ← Phase 5 (lock:lock_acquire / lock_release)
系统调用频率    ← Phase 5+ (raw_syscalls:sys_enter / sys_exit)
GPU 利用率/显存 ← GPU 轨道 G1 (NVML/go-nvml —— 非 eBPF)
GPU 数据管线    ← GPU 轨道 G2 (eBPF uprobe on libcuda/libcudart)
GPU 多卡通信    ← GPU 轨道 G3 (DCGM / dcgm-exporter)
```

所有探针同时运行，持续输出结构化事件流。GPU 维度由「NVML/DCGM 采样 + eBPF uprobe」混合采集，与 eBPF 探针汇入同一条 gRPC 全景流。

### 协议层（gRPC 统一数据流）

```
每个 eBPF 探针 → 各自的事件流
        ↓
Go Daemon: 时间对齐 + 窗口聚合 + 异常检测
        ↓
单条 gRPC 流 (每秒推送一次系统全景快照)
        ↓
Python Agent: 维护「系统状态上下文窗口」
```

### Agent 内部循环（持续运行，而非被动问答）

```python
while True:
    data = grpc_stream.receive()          # 每秒收到一次系统全景
    update_context_window(data)           # 更新 60s 滑动窗口
    check_for_anomalies(data)            # 主动检测异常模式
    if anomaly_detected:
        active_report(anomaly)           # Agent 主动推送给用户
    await user_query or timeout(1s)      # 同时等待用户提问
```

**关键设计原则：** 数据采集永远在背景运行，用户的提问只是触发最终输出，而不是触发数据采集。

---

## 四、实用价值

### 短期（Phase 1 原型）
- 技术验证为主，但方向正确
- 验证「纳秒级内核数据 → 结构化聚合 → LLM 诊断」的闭环

### 实用场景举例
- 数据库管理员面临 IO 飙升，问 Agent "为什么慢" → 30 秒内得到："进程 postgres-123 在 /data 分区发生了大量随机 4KB 读，P99 延迟 350ms，建议检查是否有未命中索引的全表扫描"
- 传统流程需要：登录 → `iostat -x 1` → `iotop` → `perf top` → 查慢查询日志 → 拼凑结论，至少 5-10 分钟

### 持续感知带来的独特能力
1. **时间序列推理** — 知道系统状态从正常到异常的连续演化
2. **多维关联分析** — 一次 gRPC 推送包含 IO + CPU + 内存的时间对齐数据，LLM 拿到完整因果关系图
3. **主动预警** — 检测到异常模式时主动推送，不需要用户先发现问题
4. **零开销瞬间查询** — Agent 内存已有过去 60 秒的系统全景图，回答问题不需要任何系统调用

---

## 五、局限性与风险

1. **eBPF 学习曲线** — 比写 Python 脚本解析 `ps` 输出陡峭得多
2. **LLM 诊断质量依赖 Prompt** — prompt 写得不好，再精确的数据也可能得出错误结论
3. **Agent 生态对结构化输入支持不足** — LangChain 工具函数的 schema 与实际数据结构之间容易产生偏差
4. **"系统慢"是复杂问题** — IO 只是其中一个维度，完整诊断需要多维度探针
5. **技术风险点：**
   - eBPF CO-RE 兼容性（需 BTF 支持，Linux 6.6 具备条件）
   - cilium/ebpf 库版本锁定
   - gRPC 流式数据积压（需窗口聚合缓解）

---

## 六、Phase 1 详细设计

### Phase 1 总目标

**构建一个最小闭环原型，让用户能问"系统为什么慢？"，Agent 通过 eBPF 采集的实时磁盘 I/O 数据给出诊断。**

闭环路径：

```
内核 tracepoint 事件
    ↓ (eBPF 探针捕获)
BPF per-event map
    ↓ (Go daemon 读取)
窗口聚合 (1s 窗口)
    ↓ (gRPC 流式推送)
Python Agent (维护 60s 上下文)
    ↓ (LLM 工具调用)
用户获得自然语言诊断
```

### 总体路线
- **Phase 1:** IO 维度验证闭环（感知 → 聚合 → 诊断）✅
- **Phase 2:** 加入 CPU 调度延迟探针，区分 CPU-bound vs IO-bound ✅
- **Phase 3:** 加入内存探针（直接回收延迟 + 页分配计数），诊断 OOM 和内存泄漏 ✅
- **Phase 4:** 加入网络探针（TCP 建连延迟），定位网络瓶颈 ✅
- Phase 5: Agent 动态生成 eBPF 探针代码
- **GPU 训练监视轨道（G1-G4，横切）:** 以训练系统为目标的多维监视，NVML + eBPF uprobe + DCGM（详见第十三节）

---

### Task 1: 项目骨架与构建系统

#### 目标
搭建完整的项目目录结构，确保所有组件的构建环境可用，跑通 "Hello World"。

#### 具体要做的事

**1.1 创建目录结构**

```
/
├── ebpf/
│   ├── probes/
│   │   └── block_io.c          # IO 延迟 eBPF 探针
│   └── headers/
│       └── common.h            # 共享结构体定义
├── daemon/
│   ├── cmd/
│   │   └── main.go             # 守护进程主入口
│   ├── pkg/
│   │   ├── loader/             # eBPF 加载器
│   │   └── metrics/            # 指标聚合逻辑
│   └── api/
│       ├── agent.proto         # gRPC 接口定义
│       └── gen/                # 生成的桩代码
├── agent/
│   ├── tools/
│   │   └── io_tools.py         # Agent IO 工具
│   ├── prompts/
│   │   └── system_prompt.txt   # 系统提示词
│   ├── grpc_client/
│   │   ├── subscriber.py       # gRPC 订阅端
│   │   └── __init__.py
│   ├── main.py                 # Agent 入口
│   └── requirements.txt        # Python 依赖
├── scripts/
│   ├── build.sh                # 构建脚本
│   └── run.sh                  # 运行脚本
├── Makefile                    # 根构建系统
└── README.md
```

**1.2 根目录 Makefile target 定义**

| Target | 命令 | 说明 |
|--------|------|------|
| `build-ebpf` | `clang -O2 -target bpf -g ...` | 编译 eBPF C 源码为 .o 对象文件 |
| `build-daemon` | `go build -o bin/daemon ./daemon/cmd/` | 编译 Go 守护进程 |
| `build-agent` | `pip install -r agent/requirements.txt` | 安装 Python 依赖 |
| `build` | 依次调用以上三个 | 全量构建 |
| `proto` | `protoc --go_out=... --python_out=...` | 生成 gRPC 桩代码 |
| `run-daemon` | `sudo ./bin/daemon` | 运行守护进程 |
| `run-agent` | `python agent/main.py` | 运行 Agent |
| `clean` | 清理构建产物 | 清理 |

**1.3 daemon/cmd/main.go（初始版本）**

```go
package main

import (
    "fmt"
    "os"
    "os/signal"
    "syscall"
)

func main() {
    fmt.Printf("Hello from Daemon, PID: %d\n", os.Getpid())
    sig := make(chan os.Signal, 1)
    signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
    <-sig
    fmt.Println("Daemon shutting down")
}
```

**1.4 agent/main.py（初始版本）**

```python
def main():
    print("Hello from Agent")
    print("Environment ready")

if __name__ == "__main__":
    main()
```

**1.5 agent/requirements.txt**

```
grpcio==1.62.0
grpcio-tools==1.62.0
protobuf==4.25.0
langchain>=0.1.0
openai>=1.0.0
```

#### 交付物
- 完整的目录树（空文件 + Makefile）
- daemon 二进制
- agent Python 环境（requirements.txt 依赖安装通过）
- Makefile 各 target 可用

#### 验收标准
```bash
cd /home/ivonjiao/code/mypro/ligent
make build          # 全量构建无错误
make run-daemon &   # 输出 "Hello from Daemon, PID: 1234"
make run-agent      # 输出 "Hello from Agent"
```

---

### Task 2: 实现 eBPF 数据采集探针 (C)

#### 目标
编写一个 eBPF 程序，挂载在内核块设备层的 tracepoint 上，捕获每个 I/O 请求的延迟，并通过 perf event array 传递给用户态。

#### 具体要做的事

**2.1 定义共享结构体 `ebpf/headers/common.h`**

```c
#ifndef __COMMON_H
#define __COMMON_H

struct io_event_t {
    unsigned int pid;            // 发起 IO 的进程 ID
    unsigned int sector;         // 磁盘扇区号
    unsigned long long latency_ns;  // IO 延迟（纳秒）
    char comm[16];               // 进程名（如 "mysql"）
};

#endif /* __COMMON_H */
```

**2.2 编写 `ebpf/probes/block_io.c`**

程序逻辑：

```
block_rq_issue (IO 请求发出时)
    ↓
获取 pid, comm（当前进程上下文）
    ↓
用 sector 作为 key，当前时间戳 (bpf_ktime_get_ns) 作为 value
    ↓
存入 BPF_HASH(start_times, u64, u64)

block_rq_complete (IO 请求完成时)
    ↓
从 BPF_HASH 中根据 sector 查找对应时间戳
    ↓
计算 latency_ns = 当前时间戳 - 发出时间戳
    ↓
组装 io_event_t 结构体
    ↓
通过 perf_event_array 发送到用户态
    ↓
从 BPF_HASH 中删除该条目
```

关键实现细节：

- 使用 `BPF_HASH(start_times, u64, u64)` — key 是请求标识（sector），value 是时间戳
- 使用 `bpf_ktime_get_ns()` 获取纳秒级时间戳
- 使用 `bpf_get_current_pid_tgid()` 获取 PID（低 32 位）
- 使用 `bpf_get_current_comm()` 获取进程名
- 使用 `perf_event_array` 传递事件（而非 ringbuf，因为 cilium/ebpf 对 perf_event_array 支持更成熟）
- 处理 hash map 查找失败的情况（被撑满提前丢弃的条目），直接忽略
- 所有代码是 **只读观测**，不修改任何内核数据

**2.3 编译命令**

```bash
clang -O2 -target bpf -g \
    -I ebpf/headers \
    -c ebpf/probes/block_io.c \
    -o ebpf/probes/block_io.o
```

`-g` 选项生成 BTF 信息，支持 CO-RE（Compile Once, Run Everywhere）。

#### 交付物
- `ebpf/headers/common.h` — 共享结构体定义
- `ebpf/probes/block_io.c` — eBPF 探针实现
- `ebpf/probes/block_io.o` — 编译后的 eBPF 对象文件

#### 验收标准
```bash
make build-ebpf
# 确认 .o 文件生成
ls -la ebpf/probes/block_io.o
# 验证 BPF 验证器无警告（可以用 bpftool 检查）
bpftool prog load ebpf/probes/block_io.o /sys/fs/bpf/block_io
bpftool prog show
```

---

### Task 3: 实现 Go 守护进程 (数据加载与转发)

#### 目标
Go 守护进程加载 eBPF 对象文件，从 perf event array 持续读取 I/O 事件，按进程聚合为延迟直方图，并通过 gRPC 流式推送给 Python Agent。

#### 具体要做的事

**3.1 gRPC proto 定义 (`daemon/api/agent.proto`)**

```protobuf
syntax = "proto3";
package agent;

service Metrics {
  rpc StreamMetrics(StreamRequest) returns (stream MetricsSnapshot);
}

message StreamRequest {
  int32 interval_ms = 1;  // 聚合推送间隔（毫秒）
}

message MetricsSnapshot {
  int64 timestamp_unix_ns = 1;
  repeated ProcessIOData processes = 2;
}

message ProcessIOData {
  int32 pid = 1;
  string comm = 2;
  int64 total_io_count = 3;
  double p50_latency_us = 4;    // 中位数延迟，微秒
  double p99_latency_us = 5;    // P99 延迟，微秒
  double avg_latency_us = 6;    // 平均延迟，微秒
  double max_latency_us = 7;    // 最大延迟，微秒
  map<string, int64> latency_buckets = 8;
  // 延迟分布分桶，如 {"0-1ms": 120, "1-5ms": 30, "5-20ms": 8, "20-100ms": 3, ">100ms": 1}
}
```

**3.2 生成的 gRPC 桩代码**

```bash
# Go 桩代码
protoc --go_out=daemon/api/gen --go_opt=paths=source_relative \
       --go-grpc_out=daemon/api/gen --go-grpc_opt=paths=source_relative \
       daemon/api/agent.proto

# Python 桩代码
python -m grpc_tools.protoc -I daemon/api \
       --python_out=agent/grpc_client \
       --grpc_python_out=agent/grpc_client \
       daemon/api/agent.proto
```

**3.3 Daemon 核心逻辑 (`daemon/cmd/main.go`)**

```
main():
  1. 解析命令行参数（gRPC 端口号，默认 :50051）
  2. 初始化 eBPF loader
  3. 加载 eBPF 程序（指定 block_io.o 路径）
  4. 打开 perf event array reader
  5. 启动 gRPC 服务器
  6. 启动两个 goroutine:

  ┌─ Goroutine 1: 事件采集器 ──────────────────────┐
  │  from perf event array 持续读取原始 io_event_t  │
  │  → 写入 metrics_buffer（带锁，按 pid 分组）      │
  └─────────────────────────────────────────────────┘

  ┌─ Goroutine 2: 聚合推送器 ───────────────────────┐
  │  timer 每秒触发                                  │
  │  → 锁定 metrics_buffer，取出当前窗口数据          │
  │  → 对每个进程计算:                               │
  │     total_count, p50, p99, avg, max, 分桶        │
  │  → 清空 metrics_buffer                           │
  │  → 通过 gRPC 流推送 MetricsSnapshot              │
  └─────────────────────────────────────────────────┘

  7. 注册 SIGINT/SIGTERM 信号处理:
     - 优雅关闭 gRPC 服务器
     - 关闭 eBPF reader
     - 卸载 eBPF 程序
     - 退出
```

**3.4 `daemon/pkg/loader/loader.go`**

- 封装 `cilium/ebpf` 的 `LoadCollection` / `LoadCollectionFromReader`
- `Load(path string) (*ebpf.Collection, error)` — 加载 .o 文件
- `Unload(coll *ebpf.Collection)` — 卸载 eBPF 程序
- 错误处理：版本不匹配、权限不足、内核不支持等情况返回明确错误

**3.5 `daemon/pkg/metrics/histogram.go`**

- 定义延迟分桶：`{"0-1ms": [0, 1000), "1-5ms": [1000, 5000), "5-20ms": [5000, 20000), "20-100ms": [20000, 100000), ">100ms": [100000, inf)}`（单位微秒）
- `ComputeBuckets(latencies []uint64) map[string]int64` — 计算分桶
- `ComputePercentiles(latencies []uint64) (p50, p99, avg, max float64)`
  - 对延迟数组排序
  - P50 = 第 50% 位置的值
  - P99 = 第 99% 位置的值
  - avg = 总和 / 总数
  - max = 最大值

#### 交付物
- `daemon/api/agent.proto` — gRPC 接口定义
- `daemon/api/gen/*.pb.go` — Go gRPC 桩代码
- `agent/grpc_client/*_pb2.py` 和 `*_pb2_grpc.py` — Python gRPC 桩代码
- `daemon/cmd/main.go` — 守护进程完整实现
- `daemon/pkg/loader/loader.go` — eBPF 加载器
- `daemon/pkg/metrics/histogram.go` — 直方图计算
- 编译后的守护进程二进制

#### 验收标准
1. 守护进程启动后输出 `"eBPF loaded successfully"` 和 `"gRPC server listening on :50051"`
2. 编写一个简单的 gRPC 测试客户端（或使用 grpcurl），连接 `StreamMetrics` RPC
3. 确认能持续收到 `MetricsSnapshot` 消息（每秒一次）
4. 数据中有真实的进程名和延迟数据
5. 运行 `dd if=/dev/sda of=/dev/null bs=1M count=100` 制造 IO 负载后，能观测到对应的 IO 事件

---

### Task 4: 实现 Python Agent 与诊断闭环

#### 目标
Agent 持续接收 gRPC 流数据，维护一个系统状态上下文窗口，LLM 能够调用工具获取实时延迟直方图，并给出自然语言诊断。

#### 具体要做的事

**4.1 gRPC 订阅端 (`agent/grpc_client/subscriber.py`)**

```python
class IOMetricsSubscriber:
    """gRPC 客户端，持续接收 daemon 推送的延迟数据"""

    def __init__(self, server_address="localhost:50051"):
        self.channel = grpc.insecure_channel(server_address)
        self.stub = agent_pb2_grpc.MetricsStub(self.channel)
        self._latest_snapshot = None
        self._history = deque(maxlen=60)  # 60 秒滑动窗口
        self._lock = threading.Lock()

    def start_streaming(self):
        """启动后台线程持续接收数据"""
        def _receive():
            try:
                for snapshot in self.stub.StreamMetrics(
                    agent_pb2.StreamRequest(interval_ms=1000)
                ):
                    with self._lock:
                        self._latest_snapshot = snapshot
                        self._history.append(snapshot)
            except grpc.RpcError as e:
                print(f"gRPC stream error: {e}")

        thread = threading.Thread(target=_receive, daemon=True)
        thread.start()

    def get_formatted_histogram(self) -> str:
        """返回当前数据的 Markdown 格式化字符串"""
        with self._lock:
            if not self._latest_snapshot:
                return "**暂无数据**（守护进程未连接或尚未收到数据）"

            lines = []
            lines.append("### 📊 实时 IO 延迟概览")
            lines.append("")
            lines.append("| 进程 | PID | IO 请求数 | P50(μs) | P99(μs) | 平均(μs) | 最大(μs) | 延迟分布 |")
            lines.append("|------|-----|----------|---------|---------|---------|---------|---------|")

            for proc in self._latest_snapshot.processes:
                # 格式化延迟分布
                buckets_str = " ".join([f"{k}:{v}" for k, v in proc.latency_buckets.items()])
                lines.append(
                    f"| {proc.comm} | {proc.pid} | {proc.total_io_count} | "
                    f"{proc.p50_latency_us:.1f} | {proc.p99_latency_us:.1f} | "
                    f"{proc.avg_latency_us:.1f} | {proc.max_latency_us:.1f} | {buckets_str} |"
                )

            if not self._latest_snapshot.processes:
                lines.append("| （无活跃 IO 进程） |")

            return "\n".join(lines)

    def get_latest_snapshot(self):
        with self._lock:
            return self._latest_snapshot

    @property
    def is_connected(self) -> bool:
        return self._latest_snapshot is not None
```

**4.2 Agent 工具定义 (`agent/tools/io_tools.py`)**

使用 OpenAI function calling schema 或 LangChain @tool：

```python
# OpenAI function calling schema
query_io_latency_histogram_schema = {
    "name": "query_io_latency_histogram",
    "description": "获取当前系统的磁盘IO延迟直方图数据，按进程分组。"
                   "包含每个进程的IO请求总数、P50/P99延迟、平均延迟、最大延迟和延迟分布分桶。"
                   "无需任何参数，直接调用即可获取最新数据。",
    "parameters": {
        "type": "object",
        "properties": {},
        "required": []
    }
}

def query_io_latency_histogram(subscriber: IOMetricsSubscriber) -> str:
    """被 LLM 调用的工具函数"""
    return subscriber.get_formatted_histogram()
```

**4.3 系统提示词 (`agent/prompts/system_prompt.txt`)**

```
# 角色定位

你是 **SysGent**，一个 Linux 内核性能诊断专家。你的核心能力是：
- 通过 eBPF（Berkeley Packet Filter）探针直接读取内核事件
- 分析进程级别的磁盘 I/O 延迟数据
- 给出精准、可操作的自然语言诊断

# 数据来源

所有数据来自内核 tracepoint 级别的 eBPF 探针，精度为纳秒级：
- block_rq_issue：I/O 请求发出时捕获
- block_rq_complete：I/O 请求完成时捕获
- 计算每个请求的端到端延迟

数据通过 gRPC 流实时推送，聚合为 1 秒窗口的延迟直方图。可用工具：
1. `query_io_latency_histogram` — 获取当前最新的 I/O 延迟全景数据

# 诊断方法论

当你收到用户关于系统性能的问题时，请按以下步骤分析：

1. **识别热点进程**：哪几个进程的 IO 请求最多、延迟最高？
2. **分析延迟特征**：
   - 整体偏高（P50 > 100μs）→ 可能是磁盘硬件瓶颈或队列深度问题
   - 长尾严重（P99 >> P50）→ 可能有锁竞争、日志刷写或资源争抢
   - 延迟分布集中在某个区间 → 可能是特定 IO 模式（如顺序 vs 随机）
3. **判断影响范围**：是高 IOPS 低延迟（正常业务负载），还是低 IOPS 高延迟（异常）？
4. **给出根因假设**：基于数据模式提出可能的根因
5. **提供排查建议**：具体的命令、配置参数或进一步排查方向

# 输出格式

诊断分三部分输出：

━━━ 实时 IO 延迟分析（基于 eBPF 内核数据）━━━

📊 延迟概览：[展示关键数据表格]

🔍 诊断结论：
- [主要发现 1]
- [主要发现 2]
- [主要发现 3]

💡 排查建议：
- [具体建议 1]
- [具体建议 2]
- [具体建议 3]

# 约束

- 严格基于数据说话，不要猜测没有数据支持的信息
- 如果数据正常（无显著延迟），如实告知用户系统状态良好
- 不要建议修改内核参数或 eBPF 程序本身
- 使用中文回答用户
```

**4.4 主循环 (`agent/main.py`)**

```python
import os
import sys
import time
import json
from typing import Any

from agent.grpc_client.subscriber import IOMetricsSubscriber
from agent.tools.io_tools import query_io_latency_histogram_schema, query_io_latency_histogram

# 选择 LLM 后端
# 选项 A: OpenAI API
# from openai import OpenAI
# client = OpenAI(api_key=os.environ["OPENAI_API_KEY"])

# 选项 B: Ollama (本地模型)
# import requests


def call_llm_with_tools(messages: list, tools: list) -> dict:
    """调用 LLM，支持 function calling"""
    # 适配具体的 LLM 后端
    response = client.chat.completions.create(
        model="gpt-4o",  # 或 "qwen2:7b" (Ollama)
        messages=messages,
        tools=tools,
        tool_choice="auto",
    )
    return response.choices[0].message


def execute_tool(tool_name: str, arguments: dict, subscriber: IOMetricsSubscriber) -> str:
    """执行 LLM 请求的工具调用"""
    if tool_name == "query_io_latency_histogram":
        return query_io_latency_histogram(subscriber)
    raise ValueError(f"Unknown tool: {tool_name}")


def main():
    # 读取系统提示词
    prompt_path = os.path.join(os.path.dirname(__file__), "prompts", "system_prompt.txt")
    with open(prompt_path, "r", encoding="utf-8") as f:
        system_prompt = f.read()

    # 启动 gRPC 订阅
    server_addr = os.environ.get("DAEMON_ADDR", "localhost:50051")
    subscriber = IOMetricsSubscriber(server_addr)
    subscriber.start_streaming()
    print(f"Connected to daemon at {server_addr}, awaiting data...")
    time.sleep(2)  # 等待首次数据

    # 对话历史
    messages = [{"role": "system", "content": system_prompt}]

    # 可用工具
    tools = [query_io_latency_histogram_schema]

    print("\n=== SysGent ready. Type 'exit' to quit. ===")

    while True:
        try:
            user_input = input("\n[你]: ")
        except EOFError:
            break

        if user_input.lower() in ("exit", "quit"):
            break

        if not user_input.strip():
            continue

        messages.append({"role": "user", "content": user_input})

        # Agent 循环 (最多 3 轮工具调用)
        max_turns = 3
        for turn in range(max_turns):
            response = call_llm_with_tools(messages, tools)

            if response.tool_calls:
                # LLM 请求调用工具
                for tool_call in response.tool_calls:
                    tool_name = tool_call.function.name
                    arguments = json.loads(tool_call.function.arguments)
                    print(f"  [Agent 调用工具: {tool_name}]")
                    result = execute_tool(tool_name, arguments, subscriber)
                    messages.append({
                        "role": "tool",
                        "tool_call_id": tool_call.id,
                        "content": result,
                    })
            else:
                # LLM 给出最终回答
                print(f"\n[Agent]:\n{response.content}")
                messages.append({"role": "assistant", "content": response.content})
                break
        else:
            # 超过最大轮数，强制输出
            print(f"\n[Agent]:\n{response.content}")
            messages.append({"role": "assistant", "content": response.content})


if __name__ == "__main__":
    main()
```

**4.5 依赖文件 (`agent/requirements.txt`)**

```
grpcio>=1.62.0
grpcio-tools>=1.62.0
protobuf>=4.25.0
openai>=1.0.0
```

#### 交付物
- `agent/grpc_client/subscriber.py` — gRPC 订阅端
- `agent/grpc_client/*_pb2.py` 和 `*_pb2_grpc.py` — gRPC 桩代码
- `agent/tools/__init__.py` — 工具包初始化
- `agent/tools/io_tools.py` — IO 工具定义
- `agent/prompts/system_prompt.txt` — 系统提示词
- `agent/main.py` — Agent 入口
- `agent/requirements.txt` — Python 依赖

#### 验收标准
1. 启动守护进程后，Python Agent 连接成功，持续收到数据
2. 输入 `"系统为什么这么慢"` 后 Agent 能调用 `query_io_latency_histogram` 工具
3. LLM 基于实时数据返回诊断，至少包含：
   - 有问题的进程名（如 dd、mysql）
   - 具体延迟指标（P50、P99）
   - 排查建议
4. 可以运行 `dd if=/dev/sda of=/dev/null bs=1M count=500` 制造 IO 负载，验证 Agent 能感知并诊断

---

### 整体验收流程

```bash
# 终端 1：编译所有组件
make build

# 终端 2：运行守护进程（需要 root 权限加载 eBPF）
sudo make run-daemon
# 预期输出:
#   Hello from Daemon, PID: 12345
#   eBPF loaded successfully
#   gRPC server listening on :50051

# 终端 3：运行 Agent
make run-agent
# 预期输出:
#   Connected to daemon at localhost:50051, awaiting data...
#   === SysGent ready. Type 'exit' to quit. ===
#   [你]:

# 终端 4：制造 IO 负载（可选，用于验证）
dd if=/dev/sda of=/dev/null bs=1M count=500

# 回到终端 3，输入：
[你]: 系统为什么这么慢

# Agent 应返回类似：
━━━ 实时 IO 延迟分析（基于 eBPF 内核数据）━━━

📊 延迟概览：
| 进程 | PID | IO 请求数 | P50(μs) | P99(μs) | 平均(μs) | 最大(μs) | 延迟分布 |
|------|-----|----------|---------|---------|---------|---------|---------|
| dd   | 5678 | 500      | 2.1     | 450.0   | 15.3    | 892.0   | 0-1ms:120 1-5ms:30 ... |

🔍 诊断结论：
...

💡 排查建议：
...
```

---

## 七、Phase 1 不做事项

为了保持专注，以下内容明确推迟到后续阶段：

| 特性 | 计划阶段 |
|------|---------|
| CPU 调度延迟探针 (sched_switch) | Phase 2 |
| 内存/网络探针 | Phase 3-4 |
| Agent 主动告警（异常检测推送） | Phase 2 |
| 长期历史数据存储 | Phase 3 |
| Web UI / Dashboard | Phase 4 |
| 动态加载/卸载探针 | Phase 5 |
| Agent 自动生成 eBPF 代码 | Phase 5 |
| 认证、授权、TLS | Phase 4 |
| 容器 / Kubernetes 集成 | Phase 5 |

---

## 八、技术决策（已确认）

| 决策项 | 结论 | 理由 |
|--------|------|------|
| 数据聚合粒度 | 窗口聚合推送（每秒汇总） | 避免逐事件推送造成的数据积压 |
| CPU 探针 | Phase 1 不做，Phase 2 加入 | 保持 Phase 1 聚焦 IO 闭环 |
| 构建工具 | Makefile | 通用、简单、无额外依赖 |
| LLM 后端 | 默认 OpenAI API，支持切换 Ollama | 先确保功能可用，后续可换本地模型 |
| 交互方式 | 问答式（Passive） | Phase 1 聚焦闭环验证，主动告警 Phase 2 加入 |
| eBPF map 类型 | perf_event_array | cilium/ebpf 库支持更成熟 |

---

## 九、Phase 2 落地状态（CPU 调度探针）

**Phase 2 已完成**，闭环为：sched_wakeup / sched_switch 探针 → daemon 聚合 → gRPC `cpu` 维度 → Agent `query_cpu_sched_latency` 工具 → CPU-bound vs IO-bound 诊断。

### 9.1 关键实现

- **eBPF 探针** `ebpf/probes/cpu_sched.c`：手动 tracepoint 布局（无 vmlinux.h），`wakeup_times` HASH map 按 TID 记录唤醒时间戳，sched_switch 时计算唤醒→运行排队延迟并经 `sched_events` PERF_EVENT_ARRAY 输出；`sched_event_t` 打包 32 字节（pid+cpu+latency_ns+comm）。
- **挂载缺陷修复**（Phase 1 遗留 bug）：`ebpf.NewCollection` 只加载不挂载，此前 perf ring 永远为空。`daemon/pkg/loader` 现在解析每个 `SEC("tracepoint/<group>/<name>")` 并用 `link.Tracepoint` 挂载；`Unload` 先关 link 再关 collection。
- **Metrics** `daemon/pkg/metrics`：重构为 spec 驱动，新增亚毫秒级 sched 桶（`0-50us / 50-200us / 200us-1ms / 1-5ms / >5ms`），`ComputeSchedBuckets`。
- **proto**：`MetricsSnapshot` 新增 `CPUSchedData cpu = 11`（`ProcessSchedData`：TID 分组 + total_wakeups + P50/P99/avg/max + 桶）。
- **Go 探针包** `daemon/pkg/cpusched`：实现 `probe.Probe` 接口（Parse/Aggregate/NewReader）。
- **Agent**：新增 `query_cpu_sched_latency` 工具 + `get_formatted_sched_latency()` 格式化；系统提示词加入 CPU 维度方法论（高唤醒延迟+多可运行线程→CPU 饱和；高 IO 延迟+低唤醒延迟→IO-bound）。

### 9.2 设计取舍

- **TID vs TGID**：CPU 维度按线程分组（多线程进程出现多行），与 IO 的进程分组不同。
- **单点采样**：`total_wakeups` 是实测样本数而非全量唤醒（sched_wakeup_new 不覆盖、可能丢样本），只作活跃度参考。
- **vendored bpf_helpers.h**：最小化 helper 子集打进 `ebpf/headers/`，`make build-ebpf` 只需 clang + linux-libc-dev，免 libbpf-dev。
- **工具链**：clang、protoc（Ubuntu 22.04 = 3.12.4）、protoc-gen-go、protoc-gen-go-grpc、uv venv。

### 9.3 后续方向

1. Agent 主动异常检测推送模式（daemon → agent 无用户提问推告警）
2. 统一 proto 支持多探针类型（oneof）
3. 更完善的错误处理和重连机制

---

## 十、Phase 3 落地状态（内存压力探针）

**Phase 3 已完成**，闭环为：mm_vmscan_direct_reclaim_begin/end + kmem/mm_page_alloc 探针 → daemon 聚合（perf 路径 + 内核计数 map 路径）→ gRPC `mem` 维度 → Agent `query_mem_pressure` 工具 → CPU-bound / IO-bound / 内存受限诊断。

### 10.1 关键实现

- **eBPF 探针** `ebpf/probes/mem_alloc.c`：三条 tracepoint 程序（手动布局，无 vmlinux.h）。
  - 直接回收延迟：`mm_vmscan_direct_reclaim_begin` 按 TGID 记 `reclaim_starts` 时间戳，`end` 计算耗时经 `reclaim_events` PERF_EVENT_ARRAY 输出 `mem_event_t`（32 字节，布局同 sched_event_t）。
  - 页分配计数：`kmem/mm_page_alloc` 在内核 `alloc_counts` HASH map（TGID → {count, comm}）就地累加 —— **不经 perf ring**，因为页分配频率极高（繁忙系统每秒百万级）会冲爆环形缓冲。daemon 每 tick 迭代读出后清零。
- **CounterProbe 可选接口** `daemon/pkg/probe/probe.go`：`AggregateCounters() proto.Message`。探针把计数聚合在内核（如页分配）而非每个事件推 perf ring 时实现此接口；daemon 每个聚合 tick 调用（与 perf 事件无关，计数始终流通）。这是首个「一探针双数据路径」的维度。
- **Metrics**：新增 ms 级内存回收桶（`0-1ms / 1-10ms / 10-100ms / 100ms-1s / >1s`），`ComputeMemBuckets`。
- **proto**：`MetricsSnapshot` 新增 `MemData mem = 12`（`reclaim`：TGID 分组回收延迟统计 + 分桶；`allocs`：TGID 分组页分配计数）。
- **Go 探针包** `daemon/pkg/memalloc`：实现 `probe.Probe`（perf 路径）与 `probe.CounterProbe`（map 路径）；`AggregateCounters` 迭代 `alloc_counts` 时**先收集后删除**（cilium/ebpf 文档明确 hash map 迭代中删 key 不安全），迭代中断则跳过本窗口计数。
- **Agent**：新增 `query_mem_pressure` 工具 + `get_formatted_mem()` 格式化（回收延迟表 + 分配计数表）；系统提示词加入内存维度方法论（高回收延迟 + 高分配率 → 内存压力/OOM 风险；回收 >100ms → 深度回收/写回；持续高分配率 → 疑似泄漏）。

### 10.2 设计取舍

- **计数走 map 不走 perf ring**：页分配事件频率远超 IO/sched，全推 perf ring 必然丢样本。内核就地累加 + 每 tick 读后清零，牺牲一点实时精度换不爆缓冲；`alloc_count` 文档注明为近似值。
- **非原子读改写**：`alloc_counts` 的 `count++` 是多核并发下的非原子读改写，可能略低估 —— 诊断量级可接受，已在 proto 注释与提示词注明。
- **回收延迟罕见**：健康系统无直接回收 → reclaim 表为空，这本身就是「内存健康」信号（提示词已要求不要误报）；分配计数表始终有数据，保证 mem 维度任何时候都可观测。
- **多线程同 TGID 并发回收**：`reclaim_starts` 按 TGID 键控，同进程多线程并发直接回收会互相覆盖时间戳（与 runqlat 同类近似），可接受。

### 10.3 后续方向

1. Agent 主动异常检测推送模式（daemon → agent 无用户提问推告警）
2. 统一 proto 支持多探针类型（oneof）
3. 网络探针（Phase 4）：TCP 建连延迟（`sock:inet_sock_set_state`，SYN_SENT→ESTABLISHED，per-process connect RTT），字段 13 预留
4. 更完善的错误处理和重连机制

---

## 十一、Phase 4 落地状态（网络探针 / TCP 建连延迟）

**Phase 4 已完成**，闭环为：`sock:inet_sock_set_state` 探针 → daemon 聚合 → gRPC `net` 维度 → Agent `query_net_connect_latency` 工具 → CPU-bound / IO-bound / 内存受限 / **网络瓶颈**诊断。

### 11.1 关键实现

- **eBPF 探针** `ebpf/probes/tcp_connect.c`：单条 tracepoint 程序（手动布局，无 vmlinux.h）。`connect()` 使 socket CLOSED→SYN_SENT 时把 `{start_ns, pid, comm}` 记入 `conn_starts` HASH map（**key = skaddr/socket 指针 u64**）；SYN_SENT→ESTABLISHED 时算握手耗时（SYN 发出→建连完成 = 客户端感知的 RTT + 服务端处理），经 `tcp_events` PERF_EVENT_ARRAY 输出 `net_event_t`（32 字节，布局同 sched/mem）。SYN_SENT 离开到任何其他状态（失败/超时/取消）只删 map 项，**不统计失败连接**。
- **软中断上下文正确性**：ESTABLISHED 事件在 softirq 处理 SYN-ACK，此刻 `bpf_get_current_pid_tgid()` 可能不是建连进程 —— 故 pid/comm 在 **SYN_SENT 时刻**（一定是调用 `connect()` 的进程）捕获存入 map value，事件携带 value 里的 pid/comm。这是本探针与前三维（全部事件态读 current）的关键差异。
- **pid 读取**：`bpf_get_current_pid_tgid() >> 32`，不复用 `ctx->common_pid` —— mem_alloc.c 踩过的 packed 逐字节读公共头 verifier 拒绝坑（off=5 size=1）直接沿用修复后的模式。只读 ctx 事件字段（offsets ≥8），sched_switch 已验证此类读取可过 verifier。
- **过滤**：仅 `protocol==IPPROTO_TCP(6)` 且 `family==AF_INET(2)/AF_INET6(10)`。服务端被动建连（LISTEN→SYN_RECV→ESTABLISHED）永不进 SYN_SENT，天然被 `oldstate==SYN_SENT` 过滤排除 —— 只测客户端主动建连。
- **proto**：`MetricsSnapshot` 新增 `NetData net = 13`（`ProcessNetConnect`：TGID 分组 + total_connects + P50/P99/avg/max + 桶）。纯 perf 路径，无 CounterProbe。
- **Metrics**：`ComputeNetBuckets`，桶镜像 IO（`0-1ms / 1-5ms / 5-20ms / 20-100ms / >100ms`）—— 建连延迟是握手/RTT 量级，毫秒尺度。
- **Go 探针包** `daemon/pkg/tcpconn`：实现 `probe.Probe`（Load/Parse/Aggregate）。`Aggregate` 按 PID(TGID) 分组 → `*pb.NetData`；空返回 nil。
- **Agent**：新增 `query_net_connect_latency` 工具 + `get_formatted_net()` 格式化；系统提示词加入网络维度方法论（建连延迟集中于 0-1ms → 网络健康；P99 落入 >100ms 桶 → RTT/丢包；某进程持续高建连延迟 → 目标网络慢；高建连延迟 + CPU/IO/内存均正常 → 网络瓶颈）。

### 11.2 设计取舍

- **仅 per-process，不读端口/地址**：探针不读 sport/dport/saddr/daddr 字段（ctx 结构仅记录布局），聚合粒度与 IO/内存一致（TGID）。无法区分同一进程连的哪个目标 —— 若某进程建连延迟高只能定位到进程，再靠外部手段（ss/抓包）细化目标。
- **不统计失败连接**：SYN_SENT→非 ESTABLISHED 只清 map，避免误把「主动放弃」当失败；诊断盲区（connection refused / connect timeout）留待后续。
- **skaddr 作 key**：socket 两次状态迁移上下文不同，只能靠 socket 指针配对；map 满（10240 并发连接）时新连接覆盖旧项，旧连接完成后查不到 start 直接丢弃（与 block_io 满 map 丢请求同类近似）。
- **空闲系统 net 表为空**：无建连即无数据，这与 alloc_counts（大流常有）不同 —— 空表是正常信号，提示词已要求不要误报；验证需显式制造建连（curl / python socket）。

### 11.3 后续方向

1. Agent 主动异常检测推送模式（daemon → agent 无用户提问推告警）✅ 已由 Phase 5 落地
2. 统一 proto 支持多探针类型（oneof）✅ 已由 Phase 5 落地
3. 更完善的错误处理和重连机制
4. 网络维度细化：连接失败计数 / 目标地址维度（读 dport/daddr，与 per-process 并存）

---

## 十二、Phase 5 落地状态（主动异常告警 + proto oneof）

**Phase 5 已完成**，闭环为：daemon 每聚合 tick 用 `alerting` 检测器评估快照 → 维度「正常→异常」「异常→恢复」两个转换点主动广播中文告警 → gRPC 流改为 `ServerMessage` oneof 信封（`snapshot` | `alert`）→ Python subscriber 解包并触发 `on_alert` → 打印横幅 +（默认开启）后台自动诊断。这落地了 Phase 2/3/4 后续方向里反复出现的两个优先级：**主动告警**（daemon → agent，无需用户提问）与 **proto oneof**。

### 12.1 关键实现

- **proto oneof** `daemon/api/agent.proto`：`StreamMetrics` 从 `stream MetricsSnapshot` 改为 `stream ServerMessage`；`ServerMessage{ oneof payload { snapshot | alert } }`。`MetricsSnapshot` 本体不动（oneof 只在流信封上，四个维度字段 1/10/11/12/13 不变）。
- **告警消息** `Alert`：timestamp / dimension / severity（目前只用 `warning`，字段预留升级） / recovered（true=恢复告警，无进程明细） / message（daemon 预构建中文摘要）+ `repeated AlertProcess`（pid/comm/count/p99/max，µs 单位）。
- **检测器** `daemon/pkg/alerting/detector.go`：`Config{ThresholdUs, MinSamples}`，四维阈值 io/mem/net >100ms、cpu >5ms（sched 兜底桶）；**mem 特意取 100ms** 对应提示词"直接回收 >100ms → 深度回收"，**不是** mem 桶的 >1s 兜底（注释已写明防止后人"修"错）；MinSamples io/cpu/mem=3、net=1（建连稀疏，单次慢连接即有诊断意义）。状态机只报两个转换点，持续异常去抖。
- **订阅者注册表** `daemon/cmd/main.go`：`metricsServer` 新增 `register/unregister/Broadcast`（buffered(16) 通道，非阻塞投递，慢消费者丢告警不阻塞 tick；register/unregister 与 Broadcast 同锁 → 无 send-on-closed 竞态）；`StreamMetrics` 重写为 select 循环（首帧立即发送 + 按 interval 推快照 + 转发告警），空快照仍包 `ServerMessage_Snapshot` 心跳（Python `HasField('snapshot')` 契约不变）。
- **Python subscriber** `agent/grpc_client/subscriber.py`：`_receive` 用 `HasField` 分支解包 snapshot / alert；**`_history` 只存解包后的 `MetricsSnapshot`**（存 ServerMessage 会破坏 `get_formatted_net` 的 `HasField('net')` 与 `timestamp_unix_ns`）；新增 `on_alert` 回调（锁外调用）+ `format_alert` 横幅（🔔 SysGent 主动告警 + top 进程表，µs 单位）。
- **Agent 自动诊断** `agent/main.py`：内层工具循环抽成 `run_diagnosis(query, conversation, client, model, tools, subscriber)` —— REPL 传共享 `messages`（保留多轮上下文），告警路径传新建 `[system, user]`（不污染 REPL 对话）；`handle_alert` 在 `start_streaming` **之前**注册，打印横幅后（`ALERT_AUTO_DIAGNOSE` 默认开，可关）单飞锁防告警风暴、后台线程跑自动诊断；恢复告警只打印不诊断。
- **单测** `tests/alerting/detector_test.go`：转换 / 持续去抖 / 恢复 / MinSamples 不足 / top-3 排序 / 空快照 / 维度消失触发恢复 / `-race` 并发。

### 12.2 设计取舍

- **告警语义**：daemon 只负责「阈值越界」检测与中文摘要，**诊断**交给 agent 的 LLM（用户已确认"自动诊断 + 横幅"）。告警是推送事件，不写入 60s 历史窗口，避免污染统计。
- **去抖**：转换点触发 = 每个异常 episode 一条告警，避免每秒刷屏；daemon 重启会重置状态，仍异常的维度会重新发一条异常告警（可接受）。
- **阈值严格大于**（`P99 > threshold`）：对齐 `computeBuckets` 的 `lat <= Limit` 语义，兜底桶阈值恰好命中上限之外。
- **`_history` 只存 snapshot**：oneof 解包在 subscriber 层完成，下游 formatter 无需感知信封。
- **net MinSamples=1**：建连本就稀疏，一次 >100ms 的慢连接已够诊断信号；io/cpu/mem 需 3 样本挡单 tick 毛刺。

### 12.3 后续方向

1. GPU 训练监视轨道（G1-G4，见第十三节）
2. 告警分级：critical 支持（`severity` 字段已预留）、连接失败 / 目标地址维度告警
3. 更完善的错误处理和重连机制

---

## 十三、GPU 训练系统监视（横切轨道 G1-G4）

> 独立于 Phase 2-5 的横切轨道。以「GPU 训练系统」为整体目标，一次性横跨 GPU / 数据管线 / 磁盘 IO 三个维度。

### 10.1 核心洞察

训练慢的根因大多数时候不在 GPU 芯片本身，而是**喂不饱 GPU**：

```
磁盘 I/O → CPU 预处理/数据增强 → H2D 拷贝 → GPU 计算 → NCCL 参数同步 → 下一轮
   ↑                                                 ↑
 数据管线慢 → GPU 空等                    多卡同步时慢卡拖累全队 (straggler)
```

`nvidia-smi` 只告诉你「GPU 利用率 20%」，不会告诉你原因是数据管线。SysGent 现有 block IO 探针恰好覆盖数据管线的**源头**（磁盘），GPU 监视补上**剩下的半条链路**，让 LLM 能看到完整因果。

### 10.2 监视维度与 NVIDIA 对接矩阵

| 维度 | 指标 | NVIDIA 对接 | 采集方式 |
|------|------|------------|---------|
| GPU 利用率 | SM 占用、GPU/mem/enc/dec util | NVML（`github.com/NVIDIA/go-nvml`） | daemon 内 1s 周期采样 |
| 显存 | VRAM 分配/碎片、OOM 前兆 | NVML per-process（`ProcessInfo`） | go-nvml |
| 功耗/温度/降频 | power、temp、clock、throttle reason | NVML | go-nvml |
| 数据管线延迟 | H2D/D2H 拷贝、kernel 启动 | eBPF uprobe on `libcuda.so`/`libcudart.so` | 新增 uprobe 探针（与 io_events 同构） |
| 磁盘喂数据 | block IO 延迟 | 现有探针 | 已有 |
| 多卡通信 | NVLink/PCIe 带宽、NCCL、straggler | DCGM（`dcgm-exporter`，Prometheus /metrics） | Prometheus 抓取或 DCGM 库 |
| 健康/错误 | Xid、ECC、设备状态事件 | NVML `EventSet` / DCGM health | 事件订阅，非轮询 |

### 10.3 对接架构（复用现有流水线）

```
NVML 采样器（Go, go-nvml）   eBPF uprobe（cudaMemcpy/cudaLaunchKernel）
   │ 1s 采样，与 IO 窗口时间对齐     │ 新增事件通道（仿 io_events）
   ▼                                ▼
Go daemon 聚合器 ── 时间对齐 + 合并 ──→ 单条 gRPC 流（MetricsSnapshot 扩展）
                                              ▼
                                    Python Agent 60s 上下文窗口
                                              ▼
                                    LLM 诊断「训练为什么慢 / GPU 为什么没吃满」
```

**技术选型依据：**

- **go-nvml**：NVIDIA 官方 cgo 绑定，运行时 `dlopen` 动态加载 `libnvidia-ml.so.1`，向后兼容任意驱动版本，无需 shell 调 `nvidia-smi`。
- **dcgm-exporter**：官方标准做法，默认暴露 `:9400/metrics`（Prometheus 格式，`DCGM_FI_DEV_*` 指标），支持多卡/多机，NVIDIA 明确用于分布式训练 straggler 监控。daemon 可直连抓取，避免自己实现 DCGM 库对接。
- **eBPF uprobe**：挂 `cudaMemcpyAsync` / `cuMemcpyHtoD` / `cuMemcpyDtoH` / `cudaLaunchKernel`，测数据管线逐调用延迟。单次 ~2µs 开销，可忽略。难点：CUDA 不同版本的函数符号名不同，需要多版本符号兼容。
- **CUPTI**：深入 GPU 内部 kernel 级 profiling 用，侵入性高，按需开启，不作为常驻采集。

**eBPF 的边界：** uprobe 只能看到「提交」侧（memcpy 什么时候发起、多久返回），看不到 GPU 内部线程/内存访问行为；后者需要 CUPTI 或 PTX 级方案，超出本轨道范围。

### 10.4 里程碑

| 里程碑 | 内容 | 验收标准 |
|--------|------|---------|
| **G1** | NVML 采样器 + proto 扩展（GpuSnapshot 字段） | daemon 每 1s 推送 GPU 利用率/显存/温度，单机可看 |
| **G2** | eBPF uprobe 数据管线延迟 + 进程归因 | 能区分「H2D 拷贝慢」vs「GPU 计算慢」 |
| **G3** | DCGM 多卡/NCCL 通信监视 | 多卡训练时能看到 straggler 卡和 all-reduce 耗时 |
| **G4** | 训练场景关联诊断 + 专属 prompt | 问「为什么训练这么慢」，LLM 输出「GPU 空等 / 数据管线瓶颈」定位 |

### 10.5 proto 扩展

- 新增 `message GpuSnapshot`（per-GPU: util、mem、power、temp、throttle、per-process 占用），与 `ProcessIOData` 并行推送。
- 多探针并存 → **proto `oneof` 从"将来"变为"必须"**：`MetricsSnapshot` 需要能同时承载 IO / CPU / GPU / 网络多类快照。

### 10.6 前置条件

- NVIDIA 驱动（含 `libnvidia-ml.so.1`），`nvidia-smi` 可用
- 至少一块 NVIDIA GPU（A100/H100 或消费级 3090/4090 均可起步）
- 多卡/NCCL 测试需 DCGM（`dcgm-exporter`）
- uprobe 探针编译需在 CUDA 环境下验证符号名
## 十四、Phase 6 落地状态（告警分级 + 网络细化 + 健壮性 + 测试/开发流程）

在 Phase 5 全闭环基础上完成四项工作：告警分级（critical）、网络维度细化（失败计数 + 目标地址分组）、守护进程与代理的健壮性加固、测试与开发流程（Go 集成测试 + pytest + make test 目标 + README）。分支 `phase6`，共 11 个提交，全部署名 `S1mpleWind <ivonjiao@gmail.com>`。

### 14.1 告警分级

- `alerting.Config` 新增 `CriticalThresholdUs`（0 = 禁用）。`DefaultConfig()` 每维补临界阈值：io 100ms→1s、cpu 5ms→50ms、mem 100ms→1s、net 100ms→1s。
- 分级语义：按 P99 最高的违规进程定级 —— `offenders[0].P99Us > CriticalThresholdUs` ⇒ `critical`，否则 `warning`；恢复告警恒为 `warning`。critical 消息前缀「⚠️ 严重：」。
- 因为临界阈值 > 告警阈值，超临界的进程必然是排序后的第一违规者，故「任一违规进程超临界」即定级 critical（测试 `TopOffenderDecides` 固化该语义）；样本数不足的进程在定级前已被过滤，不会影响定级。
- 阈值是产品默认值，集中在 `DefaultConfig()`，一处可调。

### 14.2 网络维度细化（失败计数 + 目标地址分组）

- `net_event_t` 32→52 字节：`[32:34] dport`（主机序）、`[34:36] family`、`[36:52] daddr`（16 字节 union —— 主机序 IPv4 在低 4 字节，或完整网络序 IPv6）。ESTABLISHED 分支直接从 tracepoint ctx 读 `dport/family/daddr`（同一 socket 状态迁移事件），`conn_start_t`（28B，纯内核 map 值）无需扩大。
- 失败计数走第三个 `CounterProbe` 路径（镜像 memalloc `alloc_counts`）：`conn_fail_counts` HASH map（key TGID → 24B `{count, comm}`），SYN_SENT 离开到非 ESTABLISHED 时用 conn_starts 里存的 pid/comm（softirq 上下文不能读当前任务）就地累加，daemon 每 tick 读后删。
- Go 聚合键从 `PID` 改为 `(PID, Family, Daddr[16], Dport)`：同进程连不同目标 → 多行 `ProcessNetConnect`，各带 `target_addr`（v4 主机序）/`target_addr_v6`（family==10 的完整 16 字节）/`target_family/target_port`。daemon ticker 对 perf 路径的 `connects` 与 counter 路径的 `failures` 做**子字段合并**（非整体覆盖），否则 counter 循环会清掉 perf 的建连行。
- Python `get_formatted_net` 连接表新增「目标地址 / 端口」列：v4 用 `inet_ntoa`，v6 有 `target_addr_v6` 时用 `inet_ntop` 渲染完整 128 位、无该字段时回退 `[v6低32位]` 标注（兼容旧 daemon）。失败连接仅非空时渲染「**失败建连计数**」小节；窗口回扫取最近有数据的快照。

### 14.3 健壮性

- **daemon**：探针加载失败降级（`enabled=false`，不杀 daemon，其余维度照常）；`Serve` 对 `ErrServerStopped` 不再 `log.Fatalf`（优雅关闭）；`runReader` 连续读错误退避（10 次后 100ms→1s 上限）+ `maxBufferedEvents=100_000` 有界缓冲 + 节流日志；ticker/reader/handler 均 panic-recover；`grpc.NewServer` 开启 keepalive（30s/10s + enforcement 5s）释放挂死流；loader 两条提前 return 路径补关 links、BTF 检查改为无条件。
- **agent**：LLM `create` 加 `timeout=LLM_TIMEOUT`（默认 60s，挂死端点解阻塞且单飞锁 finally 释放）；`execute_tool` 包 try/except 把错误写进 tool 结果；channel 开启 keepalive；**陈旧流 watchdog**（`_last_recv` + 20s 阈值，`_replace_channel` 锁内换 stub、锁外 close 旧 channel 解除阻塞的 iterator → 走既有重连循环）修掉「daemon 存活但停发时 `_connected` 永久为 True」；`on_alert` 回调异常隔离（不误判为流错误）；REPL 退出调 `subscriber.stop()`。

### 14.4 测试与开发流程

- **Go**：新 `daemon/cmd/main_test.go`（package main）—— 订阅注册表单测（非阻塞 Broadcast、unregister 后不 panic）+ bufconn 内存 gRPC 集成测试（首帧快照心跳、SetSnapshot 下一 tick 送达、Broadcast alert 送达、ctx 取消后 handler 返回并 unregister）；alerting critical 单测 6 个；tcpconn 目标分组 + `BuildFailuresProto` 单测；object_spec 同步校验 `conn_fail_counts` map 规格。`make test-go-race` 全绿。
- **Python**：`agent/tests/` 四个 pytest 文件（formatters/tools/run_diagnosis/reconnect，27 例）+ `pytest.ini`（`pythonpath=.`）+ `agent/requirements-dev.txt`（pytest）。
- **Makefile**：新增 `test / test-go / test-go-race / test-py / lint / cover / proto-check` 目标；`make test` 依赖 `build-ebpf` 让 object_spec 测试真正跑起来。gofmt 修掉 4 个既有测试文件的注释对齐漂移。
- **README.md**：架构、快速开始、测试工作流、已知限制。**不加 CI**（项目决定），本地 `make test` 为唯一把关。

### 14.5 遗留限制

- **失败计数是量级参考**：`conn_fail_count` / `alloc_count` 的递增原子，但 daemon 读后删与内核累加并发，数值略偏低；提示词注明为窗口内实测参考。
- **net_event_t 52B 是 C↔Go 锁步约束**：改动需同步 `common.h`、`tcpconn` 的 `rawEventSize` 与 offsets、object_spec 测试。

### 14.6 阶段 6 打磨（完整 IPv6 目标 + 原子计数，b75217e/e8cd985/6f36793/ceb79da）

- **完整 IPv6 目标**：`net_event_t` 40→52 字节，`daddr` 改为 16 字节 union —— `v4`（主机序）或 `v6`（完整 128 位网络序，memcpy `ctx->daddr_v6`）。proto 新增 `ProcessNetConnect.target_addr_v6`（bytes 12），Go 按 `(PID, Family, Daddr[16], Dport)` 分组、`family==10` 填 `TargetAddrV6`、排序 v4 按主机序数值 / v6 按 16 字节比较；Python `inet_ntop` 渲染完整 v6（无字段回退 `[v6低32位]` 标注）。此前「IPv6 只取低 32 位」的文档化限制已消除。
- **原子计数**：`alloc_counts` / `conn_fail_counts` 的 count 递增改用 `__sync_fetch_and_add`；两个计数结构去掉 `packed`（天然对齐、布局不变、消除 `-Waddress-of-packed-member`），`_Static_assert` 24B 保留。计数仍是量级参考（读后删竞态，见 14.5）。
