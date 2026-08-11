package cpusched_test

import (
	"math"
	"testing"

	pb "github.com/S1mpleWind/sysgent/daemon/api/gen"
	"github.com/S1mpleWind/sysgent/daemon/pkg/cpusched"
)

// ── Helpers ──────────────────────────────────────────────────────────────────

// makeSchedSample builds a 32-byte perf raw sample mimicking the packed C
// struct sched_event_t:
//
//	[0:4]   PID       (uint32 LE)
//	[4:8]   CPU       (uint32 LE)
//	[8:16]  LatencyNs (uint64 LE)
//	[16:32] Comm      (16 bytes)
func makeSchedSample(pid, cpu uint32, latencyNs uint64, comm string) []byte {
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
	p := &cpusched.Probe{}
	raw := makeSchedSample(1234, 3, 25_000, "worker")

	event, err := p.Parse(raw)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	e, ok := event.(cpusched.SchedEvent)
	if !ok {
		t.Fatalf("expected SchedEvent, got %T", event)
	}

	if e.PID != 1234 {
		t.Errorf("PID: got %d, want 1234", e.PID)
	}
	if e.CPU != 3 {
		t.Errorf("CPU: got %d, want 3", e.CPU)
	}
	if e.LatencyNs != 25_000 {
		t.Errorf("LatencyNs: got %d, want 25000", e.LatencyNs)
	}
	if string(e.Comm[:6]) != "worker" {
		t.Errorf("Comm: got %q, want \"worker\"", string(e.Comm[:6]))
	}
}

func TestParse_ShortSample(t *testing.T) {
	p := &cpusched.Probe{}
	_, err := p.Parse([]byte{0, 1, 2})
	if err == nil {
		t.Fatal("expected error for short sample, got nil")
	}
}

func TestParse_MaxValues(t *testing.T) {
	p := &cpusched.Probe{}
	raw := makeSchedSample(math.MaxUint32, math.MaxUint32, math.MaxUint64, "abcdefghijklmno")

	event, err := p.Parse(raw)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	e := event.(cpusched.SchedEvent)

	if e.PID != math.MaxUint32 || e.CPU != math.MaxUint32 || e.LatencyNs != math.MaxUint64 {
		t.Errorf("expected max values, got PID=%d CPU=%d LatencyNs=%d",
			e.PID, e.CPU, e.LatencyNs)
	}
}

// ── Aggregate ────────────────────────────────────────────────────────────────

func TestAggregate_Empty(t *testing.T) {
	p := &cpusched.Probe{}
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
	p := &cpusched.Probe{}
	raw := makeSchedSample(42, 0, 25_000, "test-app")
	event, _ := p.Parse(raw)

	msg := p.Aggregate([]interface{}{event})
	if msg == nil {
		t.Fatal("expected non-nil result")
	}

	data, ok := msg.(*pb.CPUSchedData)
	if !ok {
		t.Fatalf("expected *pb.CPUSchedData, got %T", msg)
	}

	if len(data.Processes) != 1 {
		t.Fatalf("expected 1 process, got %d", len(data.Processes))
	}

	proc := data.Processes[0]
	if proc.Pid != 42 {
		t.Errorf("PID: got %d, want 42", proc.Pid)
	}
	if proc.Comm != "test-app" {
		t.Errorf("Comm: got %q, want \"test-app\"", proc.Comm)
	}
	if proc.TotalWakeups != 1 {
		t.Errorf("TotalWakeups: got %d, want 1", proc.TotalWakeups)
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
	if proc.LatencyBuckets["0-50us"] != 1 {
		t.Errorf("bucket 0-50us: got %d, want 1", proc.LatencyBuckets["0-50us"])
	}
}

func TestAggregate_MultipleTIDs(t *testing.T) {
	p := &cpusched.Probe{}

	e1, _ := p.Parse(makeSchedSample(1, 0, 25_000, "thread-a"))  // 25us  → 0-50us
	e2, _ := p.Parse(makeSchedSample(2, 1, 500_000, "thread-b")) // 500us → 200us-1ms
	e3, _ := p.Parse(makeSchedSample(1, 2, 100_000, "thread-a")) // 100us → 50-200us

	msg := p.Aggregate([]interface{}{e1, e2, e3})
	data := msg.(*pb.CPUSchedData)

	if len(data.Processes) != 2 {
		t.Fatalf("expected 2 threads, got %d", len(data.Processes))
	}

	var procA, procB *pb.ProcessSchedData
	for _, proc := range data.Processes {
		switch proc.Pid {
		case 1:
			procA = proc
		case 2:
			procB = proc
		}
	}

	if procA == nil {
		t.Fatal("TID 1 not found")
	}
	if procB == nil {
		t.Fatal("TID 2 not found")
	}

	if procA.TotalWakeups != 2 {
		t.Errorf("thread-a count: got %d, want 2", procA.TotalWakeups)
	}
	if procA.Comm != "thread-a" {
		t.Errorf("thread-a comm: got %q, want \"thread-a\"", procA.Comm)
	}
	if procA.AvgLatencyUs != 62.5 {
		t.Errorf("thread-a avg: got %f, want 62.5", procA.AvgLatencyUs)
	}
	if procA.LatencyBuckets["0-50us"] != 1 || procA.LatencyBuckets["50-200us"] != 1 {
		t.Errorf("thread-a buckets: got %v, want 0-50us=1 and 50-200us=1",
			procA.LatencyBuckets)
	}

	if procB.TotalWakeups != 1 {
		t.Errorf("thread-b count: got %d, want 1", procB.TotalWakeups)
	}
	if procB.LatencyBuckets["200us-1ms"] != 1 {
		t.Errorf("thread-b bucket 200us-1ms: got %d, want 1",
			procB.LatencyBuckets["200us-1ms"])
	}
}

func TestAggregate_NullTerminatedComm(t *testing.T) {
	p := &cpusched.Probe{}

	raw := makeSchedSample(555, 0, 10_000, "python\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00")
	event, _ := p.Parse(raw)

	msg := p.Aggregate([]interface{}{event})
	data := msg.(*pb.CPUSchedData)

	proc := data.Processes[0]
	if proc.Comm != "python" {
		t.Errorf("Comm: got %q, want \"python\" (null termination not stripped)", proc.Comm)
	}
}

func TestAggregate_UnknownTypeIgnored(t *testing.T) {
	p := &cpusched.Probe{}
	msg := p.Aggregate([]interface{}{"this is not a SchedEvent"})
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
} = (*cpusched.Probe)(nil)
