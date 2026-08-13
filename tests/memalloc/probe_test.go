package memalloc_test

import (
	"math"
	"testing"

	pb "github.com/S1mpleWind/sysgent/daemon/api/gen"
	"github.com/S1mpleWind/sysgent/daemon/pkg/memalloc"
	"github.com/S1mpleWind/sysgent/daemon/pkg/probe"
)

// ── Helpers ──────────────────────────────────────────────────────────────────

// makeMemSample builds a 32-byte perf raw sample mimicking the packed C struct
// mem_event_t:
//
//	[0:4]   PID       (uint32 LE)
//	[4:8]   CPU       (uint32 LE)
//	[8:16]  LatencyNs (uint64 LE)
//	[16:32] Comm      (16 bytes)
func makeMemSample(pid, cpu uint32, latencyNs uint64, comm string) []byte {
	buf := make([]byte, 32)
	buf[0] = byte(pid)
	buf[1] = byte(pid >> 8)
	buf[2] = byte(pid >> 16)
	buf[3] = byte(pid >> 24)

	buf[4] = byte(cpu)
	buf[5] = byte(cpu >> 8)
	buf[6] = byte(cpu >> 16)
	buf[7] = byte(cpu >> 24)

	buf[8] = byte(latencyNs)
	buf[9] = byte(latencyNs >> 8)
	buf[10] = byte(latencyNs >> 16)
	buf[11] = byte(latencyNs >> 24)
	buf[12] = byte(latencyNs >> 32)
	buf[13] = byte(latencyNs >> 40)
	buf[14] = byte(latencyNs >> 48)
	buf[15] = byte(latencyNs >> 56)

	copy(buf[16:32], comm)
	return buf
}

// ── Parse ────────────────────────────────────────────────────────────────────

func TestParse_NormalSample(t *testing.T) {
	p := &memalloc.Probe{}
	raw := makeMemSample(1234, 3, 50_000, "reclaim")

	event, err := p.Parse(raw)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	e, ok := event.(memalloc.MemEvent)
	if !ok {
		t.Fatalf("expected MemEvent, got %T", event)
	}

	if e.PID != 1234 {
		t.Errorf("PID: got %d, want 1234", e.PID)
	}
	if e.CPU != 3 {
		t.Errorf("CPU: got %d, want 3", e.CPU)
	}
	if e.LatencyNs != 50_000 {
		t.Errorf("LatencyNs: got %d, want 50000", e.LatencyNs)
	}
	if string(e.Comm[:7]) != "reclaim" {
		t.Errorf("Comm: got %q, want \"reclaim\"", string(e.Comm[:7]))
	}
}

func TestParse_ShortSample(t *testing.T) {
	p := &memalloc.Probe{}
	_, err := p.Parse([]byte{0, 1, 2})
	if err == nil {
		t.Fatal("expected error for short sample, got nil")
	}
}

func TestParse_MaxValues(t *testing.T) {
	p := &memalloc.Probe{}
	raw := makeMemSample(math.MaxUint32, math.MaxUint32, math.MaxUint64, "abcdefghijklmno")

	event, err := p.Parse(raw)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	e := event.(memalloc.MemEvent)

	if e.PID != math.MaxUint32 || e.CPU != math.MaxUint32 || e.LatencyNs != math.MaxUint64 {
		t.Errorf("expected max values, got PID=%d CPU=%d LatencyNs=%d",
			e.PID, e.CPU, e.LatencyNs)
	}
}

// ── Aggregate (reclaim latency) ───────────────────────────────────────────────

func TestAggregate_Empty(t *testing.T) {
	p := &memalloc.Probe{}
	msg := p.Aggregate(nil)
	if msg != nil {
		t.Fatalf("expected nil for empty input, got %T", msg)
	}

	msg = p.Aggregate([]interface{}{})
	if msg != nil {
		t.Fatalf("expected nil for empty slice, got %T", msg)
	}
}

func TestAggregate_SingleEvent(t *testing.T) {
	p := &memalloc.Probe{}
	raw := makeMemSample(42, 0, 25_000, "test-app")
	event, _ := p.Parse(raw)

	msg := p.Aggregate([]interface{}{event})
	if msg == nil {
		t.Fatal("expected non-nil result")
	}

	data, ok := msg.(*pb.MemData)
	if !ok {
		t.Fatalf("expected *pb.MemData, got %T", msg)
	}

	if len(data.Reclaim) != 1 {
		t.Fatalf("expected 1 reclaim entry, got %d", len(data.Reclaim))
	}
	if len(data.Allocs) != 0 {
		t.Fatalf("expected 0 alloc entries from perf path, got %d", len(data.Allocs))
	}

	proc := data.Reclaim[0]
	if proc.Pid != 42 {
		t.Errorf("PID: got %d, want 42", proc.Pid)
	}
	if proc.Comm != "test-app" {
		t.Errorf("Comm: got %q, want \"test-app\"", proc.Comm)
	}
	if proc.TotalReclaims != 1 {
		t.Errorf("TotalReclaims: got %d, want 1", proc.TotalReclaims)
	}
	if proc.P50LatencyUs != 25.0 {
		t.Errorf("P50: got %f, want 25.0", proc.P50LatencyUs)
	}
	if proc.P99LatencyUs != 25.0 {
		t.Errorf("P99: got %f, want 25.0", proc.P99LatencyUs)
	}
	if proc.MaxLatencyUs != 25.0 {
		t.Errorf("Max: got %f, want 25.0", proc.MaxLatencyUs)
	}
	if proc.LatencyBuckets["0-1ms"] != 1 {
		t.Errorf("bucket 0-1ms: got %d, want 1", proc.LatencyBuckets["0-1ms"])
	}
}

func TestAggregate_MultiplePIDs(t *testing.T) {
	p := &memalloc.Probe{}

	e1, _ := p.Parse(makeMemSample(1, 0, 500, "proc-a"))         // 0.5us  → 0-1ms
	e2, _ := p.Parse(makeMemSample(2, 1, 5_000_000, "proc-b"))   // 5ms    → 1-10ms
	e3, _ := p.Parse(makeMemSample(1, 2, 200_000_000, "proc-a")) // 200ms → 100ms-1s

	msg := p.Aggregate([]interface{}{e1, e2, e3})
	data := msg.(*pb.MemData)

	if len(data.Reclaim) != 2 {
		t.Fatalf("expected 2 processes, got %d", len(data.Reclaim))
	}

	var procA, procB *pb.ProcessReclaimData
	for _, proc := range data.Reclaim {
		switch proc.Pid {
		case 1:
			procA = proc
		case 2:
			procB = proc
		}
	}

	if procA == nil {
		t.Fatal("PID 1 not found")
	}
	if procB == nil {
		t.Fatal("PID 2 not found")
	}

	if procA.TotalReclaims != 2 {
		t.Errorf("proc-a count: got %d, want 2", procA.TotalReclaims)
	}
	if procA.Comm != "proc-a" {
		t.Errorf("proc-a comm: got %q, want \"proc-a\"", procA.Comm)
	}
	if procA.AvgLatencyUs != 100_000.25 {
		t.Errorf("proc-a avg: got %f, want 100000.25", procA.AvgLatencyUs)
	}
	if procA.LatencyBuckets["0-1ms"] != 1 || procA.LatencyBuckets["100ms-1s"] != 1 {
		t.Errorf("proc-a buckets: got %v, want 0-1ms=1 and 100ms-1s=1",
			procA.LatencyBuckets)
	}

	if procB.TotalReclaims != 1 {
		t.Errorf("proc-b count: got %d, want 1", procB.TotalReclaims)
	}
	if procB.LatencyBuckets["1-10ms"] != 1 {
		t.Errorf("proc-b bucket 1-10ms: got %d, want 1",
			procB.LatencyBuckets["1-10ms"])
	}
}

func TestAggregate_NullTerminatedComm(t *testing.T) {
	p := &memalloc.Probe{}

	raw := makeMemSample(555, 0, 10_000, "python\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00")
	event, _ := p.Parse(raw)

	msg := p.Aggregate([]interface{}{event})
	data := msg.(*pb.MemData)

	proc := data.Reclaim[0]
	if proc.Comm != "python" {
		t.Errorf("Comm: got %q, want \"python\" (null termination not stripped)", proc.Comm)
	}
}

func TestAggregate_UnknownTypeIgnored(t *testing.T) {
	p := &memalloc.Probe{}
	msg := p.Aggregate([]interface{}{"this is not a MemEvent"})
	if msg != nil {
		t.Fatal("expected nil when only invalid events are passed")
	}
}

// ── AggregateCounters (page-allocation counts) ────────────────────────────────

func TestBuildAllocProto_Empty(t *testing.T) {
	msg := memalloc.BuildAllocProto(nil)
	if msg != nil {
		t.Fatalf("expected nil for empty entries, got %T", msg)
	}
}

func TestBuildAllocProto_MultipleEntries(t *testing.T) {
	entries := []memalloc.AllocEntry{
		{Pid: 100, Count: 5, Comm: "nginx"},
		{Pid: 200, Count: 1024, Comm: "python"},
	}

	msg := memalloc.BuildAllocProto(entries)
	data := msg.(*pb.MemData)

	if len(data.Reclaim) != 0 {
		t.Errorf("expected 0 reclaim entries, got %d", len(data.Reclaim))
	}
	if len(data.Allocs) != 2 {
		t.Fatalf("expected 2 alloc entries, got %d", len(data.Allocs))
	}

	var e100, e200 *pb.ProcessAllocData
	for _, e := range data.Allocs {
		switch e.Pid {
		case 100:
			e100 = e
		case 200:
			e200 = e
		}
	}

	if e100 == nil || e200 == nil {
		t.Fatal("expected both PIDs in result")
	}
	if e100.Comm != "nginx" || e100.AllocCount != 5 {
		t.Errorf("pid100: got %q/%d, want nginx/5", e100.Comm, e100.AllocCount)
	}
	if e200.Comm != "python" || e200.AllocCount != 1024 {
		t.Errorf("pid200: got %q/%d, want python/1024", e200.Comm, e200.AllocCount)
	}
}

func TestBuildAllocProto_NullTerminatedComm(t *testing.T) {
	// Comm with trailing NULs (as read back from the in-kernel struct)
	comm := [16]byte{}
	copy(comm[:], "nginx")
	entries := []memalloc.AllocEntry{{Pid: 7, Count: 3, Comm: memalloc.DecodeComm(comm)}}

	msg := memalloc.BuildAllocProto(entries)
	data := msg.(*pb.MemData)
	if data.Allocs[0].Comm != "nginx" {
		t.Errorf("Comm: got %q, want \"nginx\"", data.Allocs[0].Comm)
	}
}

// ── Interface compliance (compile-time check) ────────────────────────────────

var _ interface {
	Name() string
	ObjectPath() string
	EventsMapName() string
	EventSize() int
} = (*memalloc.Probe)(nil)

// memalloc.Probe must also satisfy the optional CounterProbe extension.
var _ probe.CounterProbe = (*memalloc.Probe)(nil)
