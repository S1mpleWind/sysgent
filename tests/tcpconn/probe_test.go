package tcpconn_test

import (
	"math"
	"testing"

	pb "github.com/S1mpleWind/sysgent/daemon/api/gen"
	"github.com/S1mpleWind/sysgent/daemon/pkg/tcpconn"
)

// ── Helpers ──────────────────────────────────────────────────────────────────

// makeNetSample builds a 32-byte perf raw sample mimicking the packed C struct
// net_event_t:
//
//	[0:4]   PID       (uint32 LE)
//	[4:8]   CPU       (uint32 LE)
//	[8:16]  LatencyNs (uint64 LE)
//	[16:32] Comm      (16 bytes)
func makeNetSample(pid, cpu uint32, latencyNs uint64, comm string) []byte {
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
	p := &tcpconn.Probe{}
	raw := makeNetSample(1234, 3, 50_000, "curl")

	event, err := p.Parse(raw)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	e, ok := event.(tcpconn.NetEvent)
	if !ok {
		t.Fatalf("expected NetEvent, got %T", event)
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
	if string(e.Comm[:4]) != "curl" {
		t.Errorf("Comm: got %q, want \"curl\"", string(e.Comm[:4]))
	}
}

func TestParse_ShortSample(t *testing.T) {
	p := &tcpconn.Probe{}
	_, err := p.Parse([]byte{0, 1, 2})
	if err == nil {
		t.Fatal("expected error for short sample, got nil")
	}
}

func TestParse_MaxValues(t *testing.T) {
	p := &tcpconn.Probe{}
	raw := makeNetSample(math.MaxUint32, math.MaxUint32, math.MaxUint64, "abcdefghijklmno")

	event, err := p.Parse(raw)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	e := event.(tcpconn.NetEvent)

	if e.PID != math.MaxUint32 || e.CPU != math.MaxUint32 || e.LatencyNs != math.MaxUint64 {
		t.Errorf("expected max values, got PID=%d CPU=%d LatencyNs=%d",
			e.PID, e.CPU, e.LatencyNs)
	}
}

// ── Aggregate (connect latency) ───────────────────────────────────────────────

func TestAggregate_Empty(t *testing.T) {
	p := &tcpconn.Probe{}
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
	p := &tcpconn.Probe{}
	raw := makeNetSample(42, 0, 25_000, "test-app")
	event, _ := p.Parse(raw)

	msg := p.Aggregate([]interface{}{event})
	if msg == nil {
		t.Fatal("expected non-nil result")
	}

	data, ok := msg.(*pb.NetData)
	if !ok {
		t.Fatalf("expected *pb.NetData, got %T", msg)
	}

	if len(data.Connects) != 1 {
		t.Fatalf("expected 1 connect entry, got %d", len(data.Connects))
	}

	proc := data.Connects[0]
	if proc.Pid != 42 {
		t.Errorf("PID: got %d, want 42", proc.Pid)
	}
	if proc.Comm != "test-app" {
		t.Errorf("Comm: got %q, want \"test-app\"", proc.Comm)
	}
	if proc.TotalConnects != 1 {
		t.Errorf("TotalConnects: got %d, want 1", proc.TotalConnects)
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
	p := &tcpconn.Probe{}

	e1, _ := p.Parse(makeNetSample(1, 0, 500, "proc-a"))          // 0.5us   → 0-1ms
	e2, _ := p.Parse(makeNetSample(2, 1, 10_000_000, "proc-b"))   // 10ms    → 5-20ms
	e3, _ := p.Parse(makeNetSample(1, 2, 200_000_000, "proc-a"))  // 200ms   → >100ms

	msg := p.Aggregate([]interface{}{e1, e2, e3})
	data := msg.(*pb.NetData)

	if len(data.Connects) != 2 {
		t.Fatalf("expected 2 processes, got %d", len(data.Connects))
	}

	var procA, procB *pb.ProcessNetConnect
	for _, proc := range data.Connects {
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

	if procA.TotalConnects != 2 {
		t.Errorf("proc-a count: got %d, want 2", procA.TotalConnects)
	}
	if procA.Comm != "proc-a" {
		t.Errorf("proc-a comm: got %q, want \"proc-a\"", procA.Comm)
	}
	if procA.AvgLatencyUs != 100_000.25 {
		t.Errorf("proc-a avg: got %f, want 100000.25", procA.AvgLatencyUs)
	}
	if procA.LatencyBuckets["0-1ms"] != 1 || procA.LatencyBuckets[">100ms"] != 1 {
		t.Errorf("proc-a buckets: got %v, want 0-1ms=1 and >100ms=1",
			procA.LatencyBuckets)
	}

	if procB.TotalConnects != 1 {
		t.Errorf("proc-b count: got %d, want 1", procB.TotalConnects)
	}
	if procB.LatencyBuckets["5-20ms"] != 1 {
		t.Errorf("proc-b bucket 5-20ms: got %d, want 1",
			procB.LatencyBuckets["5-20ms"])
	}
}

func TestAggregate_NullTerminatedComm(t *testing.T) {
	p := &tcpconn.Probe{}

	raw := makeNetSample(555, 0, 10_000, "python\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00")
	event, _ := p.Parse(raw)

	msg := p.Aggregate([]interface{}{event})
	data := msg.(*pb.NetData)

	proc := data.Connects[0]
	if proc.Comm != "python" {
		t.Errorf("Comm: got %q, want \"python\" (null termination not stripped)", proc.Comm)
	}
}

func TestAggregate_UnknownTypeIgnored(t *testing.T) {
	p := &tcpconn.Probe{}
	msg := p.Aggregate([]interface{}{"this is not a NetEvent"})
	if msg != nil {
		t.Fatal("expected nil when only invalid events are passed")
	}
}

// ── Interface compliance (compile-time check) ────────────────────────────────

var _ interface {
	Name() string
	ObjectPath() string
	EventsMapName() string
	EventSize() int
} = (*tcpconn.Probe)(nil)
