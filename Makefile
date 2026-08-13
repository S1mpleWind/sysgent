SHELL := /bin/bash

# ─── Paths ──────────────────────────────────────────────────────────────────
EBPF_SRCS := ebpf/probes/block_io.c ebpf/probes/cpu_sched.c ebpf/probes/mem_alloc.c ebpf/probes/tcp_connect.c
EBPF_OBJS := $(EBPF_SRCS:.c=.o)
EBPF_HEADERS := ebpf/headers

DAEMON_SRC := daemon/cmd/main.go
DAEMON_BIN := bin/daemon

AGENT_DIR := agent
AGENT_REQ := agent/requirements.txt
AGENT_REQ_DEV := agent/requirements-dev.txt

PROTO_SRC := daemon/api/agent.proto
PROTO_GO_DIR := daemon/api/gen
PROTO_PY_DIR := agent/grpc_client

# ─── Tools ───────────────────────────────────────────────────────────────────
CLANG   ?= clang
GO      ?= go
PYTHON  ?= python3
UV      ?= uv
PROTOC  ?= protoc
# protoc-gen-go and protoc-gen-go-grpc must be in PATH (typically ~/go/bin)
export PATH := $(HOME)/go/bin:$(PATH)

.PHONY: all build build-ebpf build-daemon build-agent proto run-daemon run-agent test test-go test-go-race test-py lint cover proto-check clean

all: build

# ─── Build All ───────────────────────────────────────────────────────────────
build: build-ebpf build-daemon build-agent
	@echo "=== All components built successfully ==="

# ─── Build eBPF ──────────────────────────────────────────────────────────────
build-ebpf: $(EBPF_OBJS)

ebpf/probes/%.o: ebpf/probes/%.c $(EBPF_HEADERS)/common.h $(EBPF_HEADERS)/bpf_helpers.h
	@mkdir -p $(dir $@)
	$(CLANG) -O2 -target bpf -g \
		-I $(EBPF_HEADERS) \
		-I /usr/include/x86_64-linux-gnu \
		-c $< \
		-o $@
	@echo "eBPF object built: $@"

# ─── Build Daemon (Go) ──────────────────────────────────────────────────────
build-daemon: $(DAEMON_BIN)

$(DAEMON_BIN): $(DAEMON_SRC)
	@mkdir -p $(dir $@)
	$(GO) build -o $@ ./daemon/cmd/
	@echo "Daemon binary built: $@"

# ─── Build Agent (Python deps) ──────────────────────────────────────────────
build-agent: $(AGENT_REQ)
	$(UV) pip install -r $(AGENT_REQ)
	@echo "Agent dependencies installed"

# ─── gRPC code generation ───────────────────────────────────────────────────
proto: $(PROTO_SRC) scripts/fix_proto_imports.py
	@mkdir -p $(PROTO_GO_DIR) $(PROTO_PY_DIR)
	# Go gRPC stubs
	$(PROTOC) --go_out=$(PROTO_GO_DIR) --go_opt=paths=source_relative \
		--go-grpc_out=$(PROTO_GO_DIR) --go-grpc_opt=paths=source_relative \
		--proto_path=daemon/api \
		$(PROTO_SRC)
	# Fix the generated Go path (move from daemon/daemon/api/gen to daemon/api/gen)
	@if [ -d "$(PROTO_GO_DIR)/daemon/api/gen" ]; then \
		mv $(PROTO_GO_DIR)/daemon/api/gen/*.go $(PROTO_GO_DIR)/ 2>/dev/null; \
		rm -rf $(PROTO_GO_DIR)/daemon; \
	fi
	# Python gRPC stubs (using uv's venv python)
	$(UV) run python -m grpc_tools.protoc -I daemon/api \
		--python_out=$(PROTO_PY_DIR) \
		--grpc_python_out=$(PROTO_PY_DIR) \
		daemon/api/agent.proto
	# Fix Python imports (make them absolute)
	$(UV) run python scripts/fix_proto_imports.py $(PROTO_PY_DIR)
	@echo "gRPC stubs generated"

# ─── Test ─────────────────────────────────────────────────────────────────────
test: test-go test-py
	@echo "=== All tests passed ==="

# test-go depends on build-ebpf so the object_spec tests actually exercise the
# C↔Go map/struct coupling against the real .o files.
test-go: build-ebpf
	$(GO) test ./... -count=1

test-go-race: build-ebpf
	$(GO) test -race ./... -count=1

test-py:
	$(UV) pip install -r $(AGENT_REQ_DEV)
	$(UV) run pytest agent/tests -q

# ─── Lint / Coverage ──────────────────────────────────────────────────────────
lint:
	@$(GO) vet ./...
	@if [ -n "$$(gofmt -l daemon/ tests/)" ]; then \
		echo "gofmt 需要修正："; \
		gofmt -l daemon/ tests/; \
		exit 1; \
	fi
	@echo "lint ok"

cover:
	$(GO) test ./... -coverprofile=/tmp/sysgent.cover
	$(GO) tool cover -func=/tmp/sysgent.cover

# Regenerate stubs then fail if any generated file drifted from what's committed.
proto-check: proto
	git diff --exit-code -- daemon/api/gen agent/grpc_client
	@echo "proto stubs in sync"

# ─── Run ─────────────────────────────────────────────────────────────────────
run-daemon: $(DAEMON_BIN)
	sudo ./$(DAEMON_BIN)

run-agent:
	$(UV) run python -m agent.main

# ─── Clean ───────────────────────────────────────────────────────────────────
clean:
	rm -f $(EBPF_OBJS) $(DAEMON_BIN)
	rm -rf bin/
	rm -f $(PROTO_GO_DIR)/*.go
	rm -f $(PROTO_PY_DIR)/*_pb2.py $(PROTO_PY_DIR)/*_pb2_grpc.py
	rm -rf __pycache__ */__pycache__ */*/__pycache__
	@echo "Cleaned all build artifacts and generated code"