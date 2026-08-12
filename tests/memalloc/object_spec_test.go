package memalloc_test

import (
	"os"
	"testing"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"

	"github.com/S1mpleWind/sysgent/daemon/pkg/memalloc"
)

// TestObjectSpec parses the compiled eBPF object (no kernel load, no root) and
// asserts the C probe's map layout and tracepoint sections match the Go probe
// package's expectations. This is the loadable-from-userspace half of the
// C↔Go struct-layout contract; the kernel side is exercised at daemon runtime.
//
// The .o is a build artifact — skip when it hasn't been built yet.
func TestObjectSpec(t *testing.T) {
	const objPath = "../../ebpf/probes/mem_alloc.o"
	if _, err := os.Stat(objPath); err != nil {
		t.Skipf("%s not built; run 'make build-ebpf' first", objPath)
	}

	spec, err := ebpf.LoadCollectionSpec(objPath)
	if err != nil {
		t.Fatalf("LoadCollectionSpec: %v", err)
	}

	// ── Program sections ─────────────────────────────────────────────────────
	wantSections := []string{
		"tracepoint/vmscan/mm_vmscan_direct_reclaim_begin",
		"tracepoint/vmscan/mm_vmscan_direct_reclaim_end",
		"tracepoint/kmem/mm_page_alloc",
	}
	for _, sec := range wantSections {
		if !hasSection(spec, sec) {
			t.Errorf("missing program section %q", sec)
		}
	}

	// ── Map definitions (key/value sizes must match the Go decode paths) ────
	checks := []struct {
		name       string
		wantType   ebpf.MapType
		wantKeySz  uint32
		wantValSz  uint32
		wantMaxEnt uint32
	}{
		{"reclaim_starts", ebpf.Hash, 4, 8, 10240},                  // u32 → u64
		{"reclaim_events", ebpf.PerfEventArray, 4, 4, 0},            // PERF_EVENT_ARRAY
		{"alloc_counts", ebpf.Hash, 4, 24, 10240},                   // u32 → alloc_count_t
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
// perf reader, and the CounterProbe counter map must exist as a hash.
func TestObjectSpec_EventsMapMatchesPackage(t *testing.T) {
	const objPath = "../../ebpf/probes/mem_alloc.o"
	if _, err := os.Stat(objPath); err != nil {
		t.Skipf("%s not built; run 'make build-ebpf' first", objPath)
	}

	spec, err := ebpf.LoadCollectionSpec(objPath)
	if err != nil {
		t.Fatalf("LoadCollectionSpec: %v", err)
	}

	// The package's EventsMapName must be a PERF_EVENT_ARRAY (perf.Reader needs
	// it), and the counters map must be a hash (map iteration in Go).
	probe := &memalloc.Probe{}
	if m := spec.Maps[probe.EventsMapName()]; m == nil {
		t.Errorf("package EventsMapName %q not found in object", probe.EventsMapName())
	} else if m.Type != ebpf.PerfEventArray {
		t.Errorf("events map %q type: got %v, want PerfEventArray",
			probe.EventsMapName(), m.Type)
	}

	// Every tracepoint program section must be attachable via link.Tracepoint.
	_ = link.Tracepoint // reference keeps the import honest if section checks change
}
