package tcpconn_test

import (
	"os"
	"testing"

	"github.com/cilium/ebpf"

	"github.com/S1mpleWind/sysgent/daemon/pkg/tcpconn"
)

// TestObjectSpec parses the compiled eBPF object (no kernel load, no root) and
// asserts the C probe's map layout and tracepoint section match the Go probe
// package's expectations. This is the loadable-from-userspace half of the
// C↔Go struct-layout contract; the kernel side is exercised at daemon runtime.
//
// The .o is a build artifact — skip when it hasn't been built yet.
func TestObjectSpec(t *testing.T) {
	const objPath = "../../ebpf/probes/tcp_connect.o"
	if _, err := os.Stat(objPath); err != nil {
		t.Skipf("%s not built; run 'make build-ebpf' first", objPath)
	}

	spec, err := ebpf.LoadCollectionSpec(objPath)
	if err != nil {
		t.Fatalf("LoadCollectionSpec: %v", err)
	}

	// ── Program sections ─────────────────────────────────────────────────────
	if !hasSection(spec, "tracepoint/sock/inet_sock_set_state") {
		t.Error("missing program section \"tracepoint/sock/inet_sock_set_state\"")
	}

	// ── Map definitions (key/value sizes must match the Go decode paths) ────
	checks := []struct {
		name       string
		wantType   ebpf.MapType
		wantKeySz  uint32
		wantValSz  uint32
		wantMaxEnt uint32
	}{
		{"conn_starts", ebpf.Hash, 8, 28, 10240},      // u64 skaddr → conn_start_t
		{"tcp_events", ebpf.PerfEventArray, 4, 4, 0},  // PERF_EVENT_ARRAY
		{"conn_fail_counts", ebpf.Hash, 4, 24, 10240}, // u32 TGID → conn_fail_count_t
	}
	for _, c := range checks {
		m, ok := spec.Maps[c.name]
		if !ok {
			t.Errorf("missing map %q", c.name)
			continue
		}
		if m.Type != c.wantType {
			t.Errorf("map %s type: got %v, want %v", c.name, m.Type, c.wantType)
		}
		if m.KeySize != c.wantKeySz {
			t.Errorf("map %s key size: got %d, want %d", c.name, m.KeySize, c.wantKeySz)
		}
		if m.ValueSize != c.wantValSz {
			t.Errorf("map %s value size: got %d, want %d", c.name, m.ValueSize, c.wantValSz)
		}
		if c.wantMaxEnt != 0 && m.MaxEntries != c.wantMaxEnt {
			t.Errorf("map %s max entries: got %d, want %d", c.name, m.MaxEntries, c.wantMaxEnt)
		}
	}
}

func hasSection(spec *ebpf.CollectionSpec, sec string) bool {
	for _, p := range spec.Programs {
		if p.SectionName == sec {
			return true
		}
	}
	return false
}

// The Go probe's events map name must resolve to a perf array for the daemon's
// perf reader.
func TestObjectSpec_EventsMapMatchesPackage(t *testing.T) {
	const objPath = "../../ebpf/probes/tcp_connect.o"
	if _, err := os.Stat(objPath); err != nil {
		t.Skipf("%s not built; run 'make build-ebpf' first", objPath)
	}

	spec, err := ebpf.LoadCollectionSpec(objPath)
	if err != nil {
		t.Fatalf("LoadCollectionSpec: %v", err)
	}

	probe := &tcpconn.Probe{}
	if m := spec.Maps[probe.EventsMapName()]; m == nil {
		t.Errorf("package EventsMapName %q not found in object", probe.EventsMapName())
	} else if m.Type != ebpf.PerfEventArray {
		t.Errorf("events map %q type: got %v, want PerfEventArray",
			probe.EventsMapName(), m.Type)
	}
}
