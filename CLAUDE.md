# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

**SysGent** (also called LNAA) is a continuously-aware Linux system diagnostic agent. It uses eBPF kernel probes to capture nanosecond-precision block I/O events, aggregates them in a Go daemon, and streams structured metrics to a Python LLM agent that provides natural-language diagnostics.

**Go module:** `github.com/S1mpleWind/sysgent` (Go 1.26.4)

## Data Flow (End-to-End)

```
Kernel block tracepoints (block_rq_issue / block_rq_complete)
    → eBPF C probe captures start/complete timestamps in BPF_HASH
    → perf_event_array sends io_event_t (36 bytes: pid+sector+latency_ns+comm)
    → Go daemon reads raw events, groups by PID
    → Metrics package computes P50/P99/avg/max + latency bucket histograms
    → gRPC server pushes MetricsSnapshot (~1s intervals, server-side streaming)
    → Python IOMetricsSubscriber receives and maintains 60s sliding window
    → LLM (OpenAI-compatible) calls query_io_latency_histogram tool
    → User receives natural-language diagnosis in Chinese
```

## Architecture

Three layers, each in its own directory:

### 1. `ebpf/` — Kernel Probes (C, compiled with clang)
- `probes/block_io.c`: Two BPF programs attached to `block_rq_issue` and `block_rq_complete` tracepoints. Uses `BPF_MAP_TYPE_HASH` (10k entries) for in-flight tracking and `BPF_MAP_TYPE_PERF_EVENT_ARRAY` for output.
- `headers/common.h`: Shared `io_event_t` struct, packed (36 bytes).
- Manually defined tracepoint context layout (no vmlinux.h).

### 2. `daemon/` — Aggregator & gRPC Server (Go)
- `cmd/main.go`: Entrypoint. Loads eBPF → opens perf reader → starts gRPC server. Three goroutines: perf event reader, 1s aggregation ticker, gRPC stream handler.
- `pkg/loader/loader.go`: Loads/unloads eBPF .o via `cilium/ebpf`, checks BTF availability.
- `pkg/metrics/histogram.go`: `ComputePercentiles` (nearest-rank) and `ComputeBuckets` (5 predefined latency buckets).
- `api/agent.proto`: gRPC service definition. `Metrics.StreamMetrics` returns server-streaming `MetricsSnapshot` containing per-process `ProcessIOData` (pid, comm, counts, P50/P99/avg/max, latency_buckets map).

### 3. `agent/` — LLM Diagnostic Agent (Python)
- `main.py`: Interactive REPL. Loads system prompt, starts gRPC subscriber, enters tool-calling loop (max 3 rounds per user query) against an OpenAI-compatible LLM.
- `grpc_client/subscriber.py`: `IOMetricsSubscriber` — connects to daemon via gRPC, auto-reconnects on loss, maintains 60s deque history.
- `tools/io_tools.py`: OpenAI function-calling schema for `query_io_latency_histogram`.
- `prompts/system_prompt.txt`: Chinese system prompt positioning SysGent as a Linux kernel performance diagnostic expert.

## Key Commands

```bash
# Build everything (eBPF .o + Go binary + Python deps)
make build

# Build individual components
make build-ebpf       # clang → ebpf/probes/block_io.o
make build-daemon     # go build → bin/daemon
make build-agent      # uv pip install

# Run (two terminals needed)
sudo make run-daemon  # requires root for eBPF; listens on :50051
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

- **eBPF struct layout**: `io_event_t` is packed (36 bytes). The Go daemon reads raw bytes at fixed offsets [0:4] PID, [4:12] sector, [12:20] latency_ns, [20:36] comm. Changing the C struct requires updating Go binary parsing in lockstep.
- **Units chain**: eBPF stores nanoseconds → Go converts to microseconds → proto/gRPC uses microseconds. Keep the chain consistent when adding new fields.
- **Latency buckets**: 5 fixed buckets named `"0-1ms"`, `"1-5ms"`, `"5-20ms"`, `"20-100ms"`, `">100ms"`. Thresholds are in microseconds.
- **gRPC streaming**: `StreamMetrics` uses server-side streaming. The Python subscriber auto-reconnects with exponential backoff (2s→30s max).
- **Phase model**: Phase 1 = block I/O only. Future phases add CPU scheduling, memory, network probes. Adding a new probe type requires: eBPF C probe → Go loader/perf reader → extended proto → Agent tool + prompt.

## Naming

- Go module: `github.com/S1mpleWind/sysgent`
- Proto package: `agent`, Go output: `daemon/api/gen/`
- Python package: `agent.grpc_client`, `agent.tools`
- System prompt persona: **SysGent**

## Current Phase Status

Phase 1 is complete. The IO diagnostic closed loop works. Next phase priorities:
1. CPU scheduling latency probe (`sched_switch` / `sched_wakeup`)
2. Active anomaly alerting (daemon → agent push without user query)
3. Proto `oneof` for multiple probe types
