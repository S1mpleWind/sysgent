# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

**SysGent** (also called LNAA) is a continuously-aware Linux system diagnostic agent. It uses eBPF kernel probes to capture nanosecond-precision block I/O events, aggregates them in a Go daemon, and streams structured metrics to a Python LLM agent that provides natural-language diagnostics.

**Go module:** `github.com/S1mpleWind/sysgent` (Go 1.26.4)

## Data Flow (End-to-End)

```
Kernel block tracepoints (block_rq_issue / block_rq_complete)
  + sched tracepoints (sched_wakeup / sched_switch)
  + vmscan direct-reclaim pair (mm_vmscan_direct_reclaim_begin / end)
  + kmem/mm_page_alloc (single event)
  + sock/inet_sock_set_state (single event, TCP state transitions)
    → block_io.c pairs issue/complete in BPF_HASH, sends io_event_t (36 B: pid+sector+latency_ns+comm)
    → cpu_sched.c times wakeup→run queueing in BPF_HASH, sends sched_event_t (32 B: pid+cpu+latency_ns+comm)
    → mem_alloc.c times direct reclaim in BPF_HASH, sends mem_event_t (32 B: pid+cpu+latency_ns+comm)
      AND accumulates page-allocation counts in-kernel (alloc_counts HASH: pid→{count, comm})
    → tcp_connect.c times SYN_SENT→ESTABLISHED in BPF_HASH (keyed by skaddr),
      sends net_event_t (32 B: pid+cpu+latency_ns+comm)
    → Go daemon reads raw events per probe, groups by PID (IO/TGID, mem/TGID, net/TGID) / TID (CPU);
      each tick also drains alloc_counts (CounterProbe path) into the same MemData
    → Metrics package computes P50/P99/avg/max + latency bucket histograms (IO + sched + mem + net granularity)
    → daemon also runs an alerting detector over each snapshot; on normal→anomalous /
      anomalous→normal transitions it Broadcasts a pre-built Chinese Alert to clients
    → gRPC server pushes ServerMessage (oneof payload: snapshot | alert, ~1s intervals,
      server-side streaming)
    → Python IOMetricsSubscriber unwraps snapshots into its 60s sliding window; alerts
      fire on_alert → handle_alert prints a banner and (ALERT_AUTO_DIAGNOSE) spawns an
      automatic diagnosis
    → LLM (OpenAI-compatible) calls query_io_latency_histogram / query_cpu_sched_latency /
      query_mem_pressure / query_net_connect_latency tools
    → User receives natural-language diagnosis in Chinese (on query, or proactively on anomaly)
```

## Architecture

Three layers, each in its own directory:

### 1. `ebpf/` — Kernel Probes (C, compiled with clang)
- `probes/block_io.c`: Two BPF programs attached to `block_rq_issue` and `block_rq_complete` tracepoints. The `start_times` map (10240-entry `BPF_MAP_TYPE_HASH`) tracks in-flight I/Os keyed by `(dev << 32) | sector` so sectors don't collide across block devices; output goes through the `io_events` `BPF_MAP_TYPE_PERF_EVENT_ARRAY`.
- `probes/cpu_sched.c`: Two BPF programs attached to `sched_wakeup` and `sched_switch` tracepoints. Times wakeup→run queueing delay (like BCC runqlat) via the `wakeup_times` map keyed by TID; output through the `sched_events` `BPF_MAP_TYPE_PERF_EVENT_ARRAY`.
- `probes/mem_alloc.c`: Three BPF programs — `mm_vmscan_direct_reclaim_begin/end` time direct-reclaim duration via the `reclaim_starts` map keyed by TGID (output through the `reclaim_events` `BPF_MAP_TYPE_PERF_EVENT_ARRAY`), and `mm_page_alloc` accumulates per-process page-allocation counts in-kernel in the `alloc_counts` HASH map (key TGID → `alloc_count_t`). The counts are drained by the daemon each tick (see `CounterProbe`) rather than pushed through the perf ring — kmem/mm_page_alloc fires on every allocation and would flood a ring.
- `probes/tcp_connect.c`: One BPF program attached to `sock/inet_sock_set_state`. Times client-side TCP connect latency: a socket entering SYN_SENT (connect()) records a start in the `conn_starts` HASH map **keyed by skaddr (socket pointer, u64) → `conn_start_t`**, and leaving SYN_SENT into ESTABLISHED computes the handshake duration and emits a `net_event_t` through the `tcp_events` `BPF_MAP_TYPE_PERF_EVENT_ARRAY`. Only successful connects are measured; a SYN_SENT leaving to any other state just deletes the pending start. Because ESTABLISHED is processed in softirq context, pid/comm are captured at SYN_SENT into the map value and carried in the event — never read from the current task at completion. pid is read via `bpf_get_current_pid_tgid() >> 32` (not `ctx->common_pid`, same as mem_alloc.c).
- `headers/common.h`: Shared packed structs `io_event_t` (36 bytes), `sched_event_t` (32 bytes), `mem_event_t` (32 bytes), `net_event_t` (32 bytes), and the map-value `alloc_count_t` (24 bytes: count + comm).
- `headers/bpf_helpers.h`: Minimal vendored subset of libbpf's `bpf_helpers.h` (SEC macro, `__uint`/`__type`, ~8 BPF helper decls) — avoids a libbpf-dev dependency; only clang + linux-libc-dev needed.
- Manually defined tracepoint context layout (no vmlinux.h).

### 2. `daemon/` — Aggregator & gRPC Server (Go)
- `cmd/main.go`: Entrypoint. Loads eBPF → attaches tracepoints → opens perf reader → starts gRPC server. Three goroutines: perf event reader, 1s aggregation ticker, gRPC stream handler. Takes positional args `[grpc_port] [ebpf_obj_path]` (defaults `:50051`, `ebpf/probes/block_io.o`). Enables gRPC reflection, so `grpcurl` can inspect the service. `StreamMetrics` pushes a `ServerMessage` every client-requested `interval_ms` (default 1s) — snapshot or forwarded alert — sending an empty snapshot heartbeat when there are no events rather than blocking. A `probeRunner` list (one per dimension) drives load/read/aggregate; aggregate results are routed to `MetricsSnapshot` by Go type. Each tick, after `SetSnapshot`, an `alerting.Detector` evaluates the snapshot and `Broadcast`s transition alerts to the subscriber registry.
- `pkg/loader/loader.go`: Loads/unloads eBPF .o via `cilium/ebpf`, checks BTF availability, and **attaches every `SEC("tracepoint/...")` program via `link.Tracepoint`** — without this the perf ring stays empty. Map resolution is left to the caller via `EventsMapName()`; the loader does not hardcode map names.
- `pkg/diskio/` + `pkg/cpusched/` + `pkg/memalloc/` + `pkg/tcpconn/`: four `probe.Probe` implementations (load/parse/aggregate per dimension). `memalloc.Probe` additionally satisfies `probe.CounterProbe` (drains its in-kernel allocation counters each tick).
- `pkg/alerting/`: the active anomaly detector. `Detector.Evaluate(snapshot)` runs each tick with per-dimension `Config{ThresholdUs, MinSamples}` (io/cpu/mem/net thresholds from `DefaultConfig()`); it only emits at the normal→anomalous and anomalous→normal transitions (persistent anomalies are debounced), building a pre-translated Chinese `*pb.Alert` (top-3 offenders by P99).
- `pkg/probe/probe.go`: the `Probe` interface plus the optional `CounterProbe` extension (`AggregateCounters() proto.Message`) for probes that accumulate counts in-kernel instead of pushing every event through the perf ring.
- `pkg/metrics/histogram.go`: `ComputePercentiles` (nearest-rank) plus spec-driven `computeBuckets` with IO (`ComputeBuckets`, 5 buckets), sched (`ComputeSchedBuckets`, sub-ms buckets), mem (`ComputeMemBuckets`, ms-scale reclaim buckets) and net (`ComputeNetBuckets`, RTT-scale connect buckets) threshold sets.
- `api/agent.proto`: gRPC service definition. `Metrics.StreamMetrics` returns server-streaming `ServerMessage`, a oneof envelope (`snapshot` or `alert`). Each `MetricsSnapshot` carries optional `disk_io`, `cpu`, `mem` and `net` dimensions (per-process/per-thread P50/P99/avg/max + latency_buckets map; `mem` also carries per-process page-allocation counts). `Alert` carries dimension/severity/recovered + a pre-built Chinese message and top-3 offending processes; the `severity` field is reserved for future `critical` grading.

### 3. `agent/` — LLM Diagnostic Agent (Python)
- `main.py`: Interactive REPL. Loads system prompt, starts gRPC subscriber, enters tool-calling loop (max 3 rounds per user query) against an OpenAI-compatible LLM. Reads `.env` from the repo root. REPL commands: `exit`, `reset` (clear history), `status` (daemon link state). Set `DEBUG=1` to trace LLM tool-call requests. Env vars: `OPENAI_API_KEY`, `OPENAI_BASE_URL`, `LLM_MODEL`, `DAEMON_ADDR`, `ALERT_AUTO_DIAGNOSE` (default on — print banner + run an automatic diagnosis when an anomaly alert arrives; off = banner only). The tool-calling loop lives in `run_diagnosis(query, conversation, client, model, tools, subscriber)`: the REPL passes its shared `messages` (multi-turn context preserved), while the alert path passes a fresh `[system, user]` list so auto-diagnoses don't pollute the interactive conversation. `handle_alert` (registered on `subscriber.on_alert` before `start_streaming`) prints the banner, skips recovered alerts, and spawns a background diagnosis guarded by a single-flight lock.
- `grpc_client/subscriber.py`: `IOMetricsSubscriber` — connects to daemon via gRPC, auto-reconnects on loss, maintains 60s deque history. Exposes `get_formatted_histogram()` (IO), `get_formatted_sched_latency()` (CPU), `get_formatted_mem()` (memory pressure: reclaim latency + alloc counts) and `get_formatted_net()` (TCP connect latency). `_receive` branches on `HasField('snapshot')`/`HasField('alert')` to unwrap the `ServerMessage` oneof — `_history` stores only the unwrapped `MetricsSnapshot` (storing the envelope would break `get_formatted_net`). Alerts are appended to a 20-entry deque and passed to the `on_alert` callback (invoked outside the lock); `format_alert(alert)` renders the `🔔 SysGent 主动告警` banner.
- `tools/io_tools.py` + `tools/cpu_tools.py` + `tools/mem_tools.py` + `tools/net_tools.py`: OpenAI function-calling schemas for `query_io_latency_histogram`, `query_cpu_sched_latency`, `query_mem_pressure` and `query_net_connect_latency`.
- `prompts/system_prompt.txt`: Chinese system prompt positioning SysGent as a Linux kernel performance diagnostic expert (CPU-bound vs IO-bound vs memory-constrained vs network-bottleneck methodology).

## Key Commands

```bash
# Build everything (eBPF .o + Go binary + Python deps)
make build

# Build individual components
make build-ebpf       # clang → ebpf/probes/block_io.o
make build-daemon     # go build → bin/daemon
make build-agent      # uv pip install

# Run (two terminals needed)
make run-daemon       # invokes sudo internally (eBPF needs root); listens on :50051
make run-agent        # interactive REPL; requires LLM API key in .env

# Regenerate gRPC stubs (after changing daemon/api/agent.proto)
make proto

# Clean all artifacts (binaries, .o, gRPC stubs, __pycache__)
make clean

# Run Go tests (single package)
go test ./daemon/pkg/metrics/ -v

# Run Go tests (external test directory)
go test ./tests/... -v

# Run all Go tests (source + external)
go test ./... -v

# Run a single test (external test directory)
go test ./tests/metrics/ -run TestComputePercentiles_Empty -v

# Run a single test (source-adjacent)
go test ./daemon/pkg/metrics/ -run TestComputePercentiles_Empty -v
```

## Prerequisites & Config

- Linux kernel ≥ 6.6 with BTF (`/sys/kernel/btf/vmlinux`), `CONFIG_DEBUG_INFO_BTF=y`
- Tools: clang, Go 1.26+, protoc + protoc-gen-go + protoc-gen-go-grpc, uv (Python)
- Copy `.env.example` → `.env` and set `OPENAI_API_KEY` (supports any OpenAI-compatible endpoint; defaults to DeepSeek)

## Important Design Constraints

- **eBPF struct layout**: `io_event_t` is packed (36 bytes; offsets [0:4] PID, [4:12] sector, [12:20] latency_ns, [20:36] comm), `sched_event_t` is packed (32 bytes; offsets [0:4] pid, [4:8] cpu, [8:16] latency_ns, [16:32] comm), `mem_event_t` is packed (32 bytes; same offsets as `sched_event_t`), and `net_event_t` is packed (32 bytes; same offsets as `sched_event_t` — but pid/comm are captured at SYN_SENT, not at event time). Go probes read raw bytes at fixed offsets — changing a C struct requires updating the matching Go binary parsing in lockstep. The `alloc_counts` map-value struct `alloc_count_t` (24 bytes: [0:8] count, [8:24] comm) is mirrored by `memalloc.allocCountValue`; the daemon decodes it via map iteration, not the perf ring.
- **Tracepoint attachment**: `ebpf.NewCollection` loads programs but never attaches them. `loader.Load` attaches every `SEC("tracepoint/<group>/<name>")` program via `link.Tracepoint` and returns the links; `loader.Unload` closes links before the collection. Probe `Unload` methods delegate to `loader.Unload` so links are never leaked.
- **Units chain**: eBPF stores nanoseconds → Go converts to microseconds → proto/gRPC uses microseconds. Keep the chain consistent when adding new fields.
- **Latency buckets**: IO buckets are `"0-1ms"`, `"1-5ms"`, `"5-20ms"`, `"20-100ms"`, `">100ms"`; sched buckets are `"0-50us"`, `"50-200us"`, `"200us-1ms"`, `"1-5ms"`, `">5ms"`; mem buckets are `"0-1ms"`, `"1-10ms"`, `"10-100ms"`, `"100ms-1s"`, `">1s"`; net buckets are `"0-1ms"`, `"1-5ms"`, `"5-20ms"`, `"20-100ms"`, `">100ms"` (mirror IO). Thresholds in microseconds; each set has a `-1` catch-all last.
- **gRPC streaming**: `StreamMetrics` uses server-side streaming. The stream element is a `ServerMessage` oneof (`snapshot` | `alert`); an empty snapshot is still wrapped as `ServerMessage_Snapshot` so the client's "no data yet" `HasField('snapshot')` contract holds. The Python subscriber auto-reconnects with exponential backoff (2s→30s max).
- **Map-name coupling**: `main.go` resolves each probe's events map via `coll.Maps[r.Probe.EventsMapName()]` — renaming a map in the C probe requires a matching change in that probe package's `eventsMapName` constant. The loader itself hardcodes no map name. `memalloc` also resolves its counter map (`alloc_counts`) from the stored collection inside `AggregateCounters`, coupled to `countersMapName`.
- **CounterProbe path**: probes that aggregate counts in-kernel (e.g. memory page allocations — kmem/mm_page_alloc is far too hot for the perf ring) implement `probe.CounterProbe`; the daemon calls `AggregateCounters()` every tick (independent of perf events) and merges the result into the snapshot by Go type. Both the perf path and the counter path may populate the same `MemData` — `main.go` merges sub-fields rather than overwriting.
- **Generated stubs are committed**: `daemon/api/gen/*.pb.go` and `agent/grpc_client/*_pb2*.py` are checked in. `make proto` regenerates them and post-processes the output (moves the nested Go package dir into place; `scripts/fix_proto_imports.py` rewrites the Python imports to absolute). `make clean` deletes them.
- **Phase model**: Phase 1 = block I/O; Phase 2 = CPU scheduling latency; Phase 3 = memory pressure (direct-reclaim latency + page-allocation counts); Phase 4 = TCP connect latency. Adding a new probe type requires: eBPF C probe → Go probe package (Probe interface, plus CounterProbe if it accumulates in-kernel counts) → extended proto → Agent tool + prompt.
- **skaddr-keyed maps**: `tcp_connect.c`'s `conn_starts` map is keyed by the socket pointer (u64), not pid — unlike the pid-keyed `start_times`/`wakeup_times`/`reclaim_starts` in the other three probes. This is required because a socket's two state transitions (SYN_SENT → ESTABLISHED) fire in different contexts and must be paired by the socket itself. Because the ESTABLISHED event runs in softirq context, pid/comm must be captured at SYN_SENT into the map value.

## Naming

- Go module: `github.com/S1mpleWind/sysgent`
- Proto package: `agent`, Go output: `daemon/api/gen/`
- Python package: `agent.grpc_client`, `agent.tools`
- System prompt persona: **SysGent**

## Current Phase Status

Phase 1 (block I/O), Phase 2 (CPU scheduling latency), Phase 3 (memory pressure), Phase 4 (TCP connect latency) and Phase 5 (active anomaly alerting + proto oneof) are complete. All four probes flow end-to-end: eBPF → daemon (with tracepoint attachment) → gRPC → Python agent, and the agent can distinguish CPU-bound vs IO-bound vs memory-constrained vs network-bottleneck. The memory probe is the first to carry two data paths — direct-reclaim latency through the perf ring and page-allocation counts drained from an in-kernel map via the `CounterProbe` extension. The network probe is the first to key its start map by skaddr (socket pointer) rather than pid, because SYN_SENT→ESTABLISHED fires across two contexts and pid/comm must be captured at connect time (softirq context at completion). Phase 5 added a daemon-side detector that proactively pushes dimension alerts (daemon → agent, no user query) over a `ServerMessage` oneof stream, and the agent prints a banner plus (by default) runs an automatic diagnosis when an anomaly arrives. Next phase priorities:
1. GPU training-monitoring track (G1–G4) — explicitly deferred per project direction
2. Alert grading (critical support; the `severity` field is reserved) and network-dimension refinement (connect-failure counts, target-address grouping)
3. More robust error handling and reconnect mechanics
