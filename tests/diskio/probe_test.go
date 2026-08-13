package diskio_test

import (
	"math"
	"testing"

	pb "github.com/S1mpleWind/sysgent/daemon/api/gen"
	"github.com/S1mpleWind/sysgent/daemon/pkg/diskio"
)

// ── Helpers ──────────────────────────────────────────────────────────────────

// makeSample builds a 36-byte perf raw sample mimicking the packed C struct:
//
//	[0:4]   PID       (uint32 LE)
//	[4:12]  Sector    (uint64 LE)
//	[12:20] LatencyNs (uint64 LE)
//	[20:36] Comm      (16 bytes)
func makeSample(pid uint32, sector uint64, latencyNs uint64, comm string) []byte {
	buf := make([]byte, 36)
	buf[0] = byte(pid)
	buf[1] = byte(pid >> 8)
	buf[2] = byte(pid >> 16)
	buf[3] = byte(pid >> 24)

	buf[4] = byte(sector)
	buf[5] = byte(sector >> 8)
	buf[6] = byte(sector >> 16)
	buf[7] = byte(sector >> 24)
	buf[8] = byte(sector >> 32)
	buf[9] = byte(sector >> 40)
	buf[10] = byte(sector >> 48)
	buf[11] = byte(sector >> 56)

	buf[12] = byte(latencyNs)
	buf[13] = byte(latencyNs >> 8)
	buf[14] = byte(latencyNs >> 16)
	buf[15] = byte(latencyNs >> 24)
	buf[16] = byte(latencyNs >> 32)
	buf[17] = byte(latencyNs >> 40)
	buf[18] = byte(latencyNs >> 48)
	buf[19] = byte(latencyNs >> 56)

	copy(buf[20:36], comm)
	return buf
}

// ── Parse ────────────────────────────────────────────────────────────────────

func TestParse_NormalSample(t *testing.T) {
	p := &diskio.Probe{}
	raw := makeSample(1234, 1<<32+1, 1_500_000, "dd")

	event, err := p.Parse(raw)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	e, ok := event.(diskio.IOEvent)
	if !ok {
		t.Fatalf("expected IOEvent, got %T", event)
	}

	if e.PID != 1234 {
		t.Errorf("PID: got %d, want 1234", e.PID)
	}
	if e.Sector != 1<<32+1 {
		t.Errorf("Sector: got %d, want %d", e.Sector, 1<<32+1)
	}
	if e.LatencyNs != 1_500_000 {
		t.Errorf("LatencyNs: got %d, want 1500000", e.LatencyNs)
	}
	if string(e.Comm[:2]) != "dd" {
		t.Errorf("Comm: got %q, want \"dd\"", string(e.Comm[:2]))
	}
}

func TestParse_LargeSector(t *testing.T) {
	p := &diskio.Probe{}
	raw := makeSample(1, 5_000_000_000, 100_000, "test")

	event, err := p.Parse(raw)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	e := event.(diskio.IOEvent)

	if e.Sector != 5_000_000_000 {
		t.Errorf("Sector: got %d, want %d (truncation detected)", e.Sector, 5_000_000_000)
	}
}

func TestParse_ShortSample(t *testing.T) {
	p := &diskio.Probe{}
	_, err := p.Parse([]byte{0, 1, 2})
	if err == nil {
		t.Fatal("expected error for short sample, got nil")
	}
}

func TestParse_ZeroValues(t *testing.T) {
	p := &diskio.Probe{}
	raw := makeSample(0, 0, 0, "")

	event, err := p.Parse(raw)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	e := event.(diskio.IOEvent)

	if e.PID != 0 || e.Sector != 0 || e.LatencyNs != 0 {
		t.Errorf("expected all zero, got PID=%d Sector=%d LatencyNs=%d",
			e.PID, e.Sector, e.LatencyNs)
	}
}

func TestParse_MaxValues(t *testing.T) {
	p := &diskio.Probe{}
	raw := makeSample(math.MaxUint32, math.MaxUint64, math.MaxUint64, "abcdefghijklmno")

	event, err := p.Parse(raw)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	e := event.(diskio.IOEvent)

	if e.PID != math.MaxUint32 {
		t.Errorf("PID: got %d, want MaxUint32", e.PID)
	}
	if e.Sector != math.MaxUint64 {
		t.Errorf("Sector: got %d, want MaxUint64", e.Sector)
	}
	if e.LatencyNs != math.MaxUint64 {
		t.Errorf("LatencyNs: got %d, want MaxUint64", e.LatencyNs)
	}
}

// ── Aggregate ────────────────────────────────────────────────────────────────

func TestAggregate_Empty(t *testing.T) {
	p := &diskio.Probe{}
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
	p := &diskio.Probe{}
	raw := makeSample(42, 100, 2_500_000, "test-app")
	event, _ := p.Parse(raw)

	msg := p.Aggregate([]interface{}{event})
	if msg == nil {
		t.Fatal("expected non-nil result")
	}

	data, ok := msg.(*pb.DiskIOData)
	if !ok {
		t.Fatalf("expected *pb.DiskIOData, got %T", msg)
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
	if proc.TotalIoCount != 1 {
		t.Errorf("TotalIoCount: got %d, want 1", proc.TotalIoCount)
	}
	if proc.P50LatencyUs != 2500.0 {
		t.Errorf("P50: got %f, want 2500.0", proc.P50LatencyUs)
	}
	if proc.P99LatencyUs != 2500.0 {
		t.Errorf("P99: got %f, want 2500.0", proc.P99LatencyUs)
	}
	if proc.MaxLatencyUs != 2500.0 {
		t.Errorf("Max: got %f, want 2500.0", proc.MaxLatencyUs)
	}
	if proc.LatencyBuckets["1-5ms"] != 1 {
		t.Errorf("bucket 1-5ms: got %d, want 1", proc.LatencyBuckets["1-5ms"])
	}
}

func TestAggregate_MultiplePIDs(t *testing.T) {
	p := &diskio.Probe{}

	e1, _ := p.Parse(makeSample(1, 0, 1_000_000, "proc-a"))
	e2, _ := p.Parse(makeSample(2, 0, 10_000_000, "proc-b"))
	e3, _ := p.Parse(makeSample(1, 1, 2_000_000, "proc-a"))

	msg := p.Aggregate([]interface{}{e1, e2, e3})
	data := msg.(*pb.DiskIOData)

	if len(data.Processes) != 2 {
		t.Fatalf("expected 2 processes, got %d", len(data.Processes))
	}

	var procA, procB *pb.ProcessIOData
	for _, proc := range data.Processes {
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

	if procA.TotalIoCount != 2 {
		t.Errorf("proc-a count: got %d, want 2", procA.TotalIoCount)
	}
	if procA.Comm != "proc-a" {
		t.Errorf("proc-a comm: got %q, want \"proc-a\"", procA.Comm)
	}
	if procA.AvgLatencyUs != 1500.0 {
		t.Errorf("proc-a avg: got %f, want 1500.0", procA.AvgLatencyUs)
	}
	if procA.P50LatencyUs != 2000.0 {
		t.Errorf("proc-a P50: got %f, want 2000.0", procA.P50LatencyUs)
	}

	if procB.TotalIoCount != 1 {
		t.Errorf("proc-b count: got %d, want 1", procB.TotalIoCount)
	}
	if procB.AvgLatencyUs != 10000.0 {
		t.Errorf("proc-b avg: got %f, want 10000.0", procB.AvgLatencyUs)
	}
}

func TestAggregate_NullTerminatedComm(t *testing.T) {
	p := &diskio.Probe{}

	raw := makeSample(3306, 0, 500_000, "mysql\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00")
	event, _ := p.Parse(raw)

	msg := p.Aggregate([]interface{}{event})
	data := msg.(*pb.DiskIOData)

	proc := data.Processes[0]
	if proc.Comm != "mysql" {
		t.Errorf("Comm: got %q, want \"mysql\" (null termination not stripped)", proc.Comm)
	}
}

func TestAggregate_UnknownTypeIgnored(t *testing.T) {
	p := &diskio.Probe{}
	msg := p.Aggregate([]interface{}{"this is not an IOEvent"})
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
} = (*diskio.Probe)(nil)
