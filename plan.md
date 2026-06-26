# LNAA (Linux Native AI Agent) - 项目规划

## 一、项目愿景：构建操作系统的原生智能层

### 核心问题
当前操作系统缺少一个「理解层」——一个能回答"现在系统在做什么？为什么？"的组件。

- 传统操作系统：硬件 → 内核资源管理 → 用户态进程（缺少理解层）
- 我们的方案：硬件 → 内核资源管理 → 用户态进程，中间通过 eBPF tracepoint 捕获内核事件流 → Go Daemon 聚合 → LLM Agent 理解并输出诊断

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
内存分配延迟    ← Phase 3 (kmem:mm_page_alloc)
网络延迟       ← Phase 4 (net:net_dev_xmit / netif_receive_skb)
文件系统操作    ← Phase 4+ (ext4/ext4_* / f2fs/f2fs_*)
锁竞争         ← Phase 5 (lock:lock_acquire / lock_release)
系统调用频率    ← Phase 5+ (raw_syscalls:sys_enter / sys_exit)
```

所有探针同时运行，持续输出结构化事件流。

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

## 六、Phase 1 任务分解

### 总体路线
- Phase 1: IO 维度验证闭环（感知 → 聚合 → 诊断）
- Phase 2: 加入 CPU 调度延迟探针，区分 CPU-bound vs IO-bound
- Phase 3: 加入内存探针，诊断 OOM 和内存泄漏
- Phase 4: 加入网络探针，定位网络瓶颈
- Phase 5: Agent 动态生成 eBPF 探针代码

### Phase 1 具体任务

#### Task 1: 项目骨架与构建系统
- 创建完整目录结构
- 实现根目录 Makefile（build-ebpf / build-daemon / build-agent / build）
- daemon 和 agent 各自打印 "Hello from Daemon/Agent" 验证环境

#### Task 2: 实现 eBPF 数据采集探针 (C)
- 挂载 `tracepoint/block/block_rq_issue` 和 `tracepoint/block/block_rq_complete`
- 计算每个 I/O 请求的响应时间（纳秒）
- 通过 BPF map（perf_event_array）传递结构化数据：pid、comm、sector、latency_ns
- 编译通过（clang），无 BPF 验证器警告

#### Task 3: 实现 Go 守护进程 (数据加载与转发)
- 使用 `cilium/ebpf` 库加载 eBPF 对象文件
- 从 perf event map 持续读取 I/O 事件
- **窗口聚合策略：** 每 1s 聚合一次（非逐事件推送），计算每个进程的 total_io_count、total_latency、max_latency、延迟分桶
- 定义 `agent.proto`，包含 `StreamMetrics` RPC（服务端流式推送 `IOLatencyEvent`）
- 生成 Go 和 Python 的 gRPC 桩代码

#### Task 4: 实现 Python Agent 与诊断闭环
- 创建 `IOMetricsSubscriber` 接收 gRPC 数据流
- 定义 Agent 工具 `query_io_latency_histogram`，返回结构化延迟直方图
- 编写系统提示词，将 LLM 角色定义为"Linux 内核诊断专家"
- 实现交互循环：用户提问 → Agent 调用工具 → 获取数据 → 给出诊断

---

## 七、技术决策（待确认）

1. **数据聚合粒度：** 推荐窗口聚合推送（每秒汇总），而非逐事件推送
2. **CPU 调度探针：** Phase 1 仅 IO，Phase 2 加入
3. **LLM 选择：** OpenAI API vs 本地模型（Ollama / qwen2），会影响依赖和成本
4. **交互方式：** 纯问答式 vs 监控 + 告警式（建议 Phase 1 问答式，后续加入主动告警）
5. **构建工具：** Makefile（根目录统一调度）