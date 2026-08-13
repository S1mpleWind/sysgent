package tcpconn_test

import (
	"encoding/binary"
	"math"
	"testing"

	pb "github.com/S1mpleWind/sysgent/daemon/api/gen"
	"github.com/S1mpleWind/sysgent/daemon/pkg/probe"
	"github.com/S1mpleWind/sysgent/daemon/pkg/tcpconn"
)

// ── Helpers ──────────────────────────────────────────────────────────────────

// makeNetSample builds a 40-byte perf raw sample mimicking the packed C struct
// net_event_t:
//
//	[0:4]   PID       (uint32 LE)
//	[4:8]   CPU       (uint32 LE)
//	[8:16]  LatencyNs (uint64 LE)
//	[16:32] Comm      (16 bytes)
//	[32:34] Dport     (uint16 LE)
//	[34:36] Family    (uint16 LE)
//	[36:40] Daddr     (uint32 LE)
func makeNetSample(pid, cpu uint32, latencyNs uint64, comm string,
	dport uint16, family uint16, daddr uint32) []byte {

	buf := make([]byte, 40)
	binary.LittleEndian.PutUint32(buf[0:4], pid)
	binary.LittleEndian.PutUint32(buf[4:8], cpu)
	binary.LittleEndian.PutUint64(buf[8:16], latencyNs)
	copy(buf[16:32], comm)
	binary.LittleEndian.PutUint16(buf[32:34], dport)
	binary.LittleEndian.PutUint16(buf[34:36], family)
	binary.LittleEndian.PutUint32(buf[36:40], daddr)
	return buf
}

// loopbackAddr is 127.0.0.1 in host-order uint32 (the convention in net_event_t).
const loopbackAddr = 0x7f000001

// ── Parse ────────────────────────────────────────────────────────────────────

func TestParse_NormalSample(t *testing.T) {
	p := &tcpconn.Probe{}
	raw := makeNetSample(1234, 3, 50_000, "curl", 443, 2, loopbackAddr)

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
	if e.Dport != 443 {
		t.Errorf("Dport: got %d, want 443", e.Dport)
	}
	if e.Family != 2 {
		t.Errorf("Family: got %d, want 2 (AF_INET)", e.Family)
	}
	if e.Daddr != loopbackAddr {
		t.Errorf("Daddr: got 0x%x, want 0x%x", e.Daddr, loopbackAddr)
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
	raw := makeNetSample(math.MaxUint32, math.MaxUint32, math.MaxUint64,
		"abcdefghijklmno", math.MaxUint16, math.MaxUint16, math.MaxUint32)

	event, err := p.Parse(raw)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	e := event.(tcpconn.NetEvent)

	if e.PID != math.MaxUint32 || e.CPU != math.MaxUint32 || e.LatencyNs != math.MaxUint64 {
		t.Errorf("expected max values, got PID=%d CPU=%d LatencyNs=%d",
			e.PID, e.CPU, e.LatencyNs)
	}
	if e.Dport != math.MaxUint16 || e.Family != math.MaxUint16 || e.Daddr != math.MaxUint32 {
		t.Errorf("expected max target values, got Dport=%d Family=%d Daddr=%d",
			e.Dport, e.Family, e.Daddr)
	}
}

// ── Aggregate (connect latency, grouped by process × target) ─────────────────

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
	raw := makeNetSample(42, 0, 25_000, "test-app", 443, 2, loopbackAddr)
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
	if proc.TargetAddr != loopbackAddr || proc.TargetPort != 443 || proc.TargetFamily != 2 {
		t.Errorf("target: got %v:%d fam=%d, want 127.0.0.1:443 fam=2",
			proc.TargetAddr, proc.TargetPort, proc.TargetFamily)
	}
}

func TestAggregate_MultipleTargets(t *testing.T) {
	p := &tcpconn.Probe{}

	// Same PID (1) connecting to two different targets → two rows.
	e1, _ := p.Parse(makeNetSample(1, 0, 500, "proc-a", 80, 2, loopbackAddr))        // 127.0.0.1:80, 0.5us → 0-1ms
	e2, _ := p.Parse(makeNetSample(1, 1, 200_000_000, "proc-a", 443, 2, 0x0a000005)) // 10.0.0.5:443, 200ms → >100ms
	e3, _ := p.Parse(makeNetSample(2, 1, 10_000_000, "proc-b", 443, 2, 0x0a000005))  // 10.0.0.5:443, 10ms → 5-20ms

	msg := p.Aggregate([]interface{}{e1, e2, e3})
	data := msg.(*pb.NetData)

	if len(data.Connects) != 3 {
		t.Fatalf("expected 3 rows (proc-a:2 targets + proc-b), got %d", len(data.Connects))
	}

	byKey := map[[3]uint32]*pb.ProcessNetConnect{}
	for _, proc := range data.Connects {
		byKey[[3]uint32{uint32(proc.Pid), proc.TargetAddr, proc.TargetPort}] = proc
	}

	// 127.0.0.1:80 — one fast connect.
	a80 := byKey[[3]uint32{1, loopbackAddr, 80}]
	if a80 == nil {
		t.Fatal("pid 1 → 127.0.0.1:80 row missing")
	}
	if a80.TotalConnects != 1 || a80.LatencyBuckets["0-1ms"] != 1 {
		t.Errorf("a80: count=%d want 1, buckets=%v", a80.TotalConnects, a80.LatencyBuckets)
	}

	// 10.0.0.5:443 — one slow connect.
	a443 := byKey[[3]uint32{1, 0x0a000005, 443}]
	if a443 == nil {
		t.Fatal("pid 1 → 10.0.0.5:443 row missing")
	}
	if a443.TotalConnects != 1 || a443.LatencyBuckets[">100ms"] != 1 {
		t.Errorf("a443: count=%d want 1, buckets=%v", a443.TotalConnects, a443.LatencyBuckets)
	}
	if a443.AvgLatencyUs != 200_000.0 {
		t.Errorf("a443 avg: got %f, want 200000.0", a443.AvgLatencyUs)
	}

	// proc-b to 10.0.0.5:443.
	b443 := byKey[[3]uint32{2, 0x0a000005, 443}]
	if b443 == nil {
		t.Fatal("pid 2 → 10.0.0.5:443 row missing")
	}
	if b443.Comm != "proc-b" || b443.LatencyBuckets["5-20ms"] != 1 {
		t.Errorf("b443: comm=%q buckets=%v", b443.Comm, b443.LatencyBuckets)
	}
}

func TestAggregate_SortedByPIDThenTarget(t *testing.T) {
	p := &tcpconn.Probe{}
	// Deliberately inserted out of order; result must be sorted by (pid, daddr, dport).
	e1, _ := p.Parse(makeNetSample(2, 0, 100, "b", 443, 2, 0x0a000005))
	e2, _ := p.Parse(makeNetSample(1, 0, 100, "a", 443, 2, 0x0a000005))
	e3, _ := p.Parse(makeNetSample(1, 0, 100, "a", 80, 2, loopbackAddr))

	data := p.Aggregate([]interface{}{e1, e2, e3}).(*pb.NetData)
	if len(data.Connects) != 3 {
		t.Fatalf("expected 3 rows, got %d", len(data.Connects))
	}
	// daddr sorts numerically: 10.0.0.5 (0x0a000005) < 127.0.0.1 (0x7f000001).
	for i, want := range []struct {
		pid          int32
		daddr, dport uint32
	}{
		{1, 0x0a000005, 443},
		{1, loopbackAddr, 80},
		{2, 0x0a000005, 443},
	} {
		got := data.Connects[i]
		if got.Pid != want.pid || got.TargetAddr != want.daddr || got.TargetPort != want.dport {
			t.Errorf("row %d: got pid=%d %d:%d, want pid=%d %d:%d",
				i, got.Pid, got.TargetAddr, got.TargetPort, want.pid, want.daddr, want.dport)
		}
	}
}

func TestAggregate_NullTerminatedComm(t *testing.T) {
	p := &tcpconn.Probe{}

	raw := makeNetSample(555, 0, 10_000,
		"python\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00", 5432, 2, loopbackAddr)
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

// ── BuildFailuresProto (failed-connect counts) ───────────────────────────────

func TestBuildFailuresProto_Empty(t *testing.T) {
	msg := tcpconn.BuildFailuresProto(nil)
	if msg != nil {
		t.Fatalf("expected nil for empty input, got %T", msg)
	}
	msg = tcpconn.BuildFailuresProto([]tcpconn.FailEntry{})
	if msg != nil {
		t.Fatalf("expected nil for empty slice, got %T", msg)
	}
}

func TestBuildFailuresProto_Entries(t *testing.T) {
	msg := tcpconn.BuildFailuresProto([]tcpconn.FailEntry{
		{Pid: 10, Count: 3, Comm: "curl"},
		{Pid: 20, Count: 1, Comm: "ssh"},
	})
	if msg == nil {
		t.Fatal("expected non-nil result")
	}
	data := msg.(*pb.NetData)
	if len(data.Failures) != 2 {
		t.Fatalf("expected 2 failures, got %d", len(data.Failures))
	}
	if data.Connects != nil {
		t.Error("connects should be nil (failure path only populates Failures)")
	}
	byPid := map[int32]*pb.ProcessNetFailure{}
	for _, f := range data.Failures {
		byPid[f.Pid] = f
	}
	if f := byPid[10]; f == nil || f.Comm != "curl" || f.FailedConnects != 3 {
		t.Errorf("pid 10: got %+v, want curl × 3", f)
	}
	if f := byPid[20]; f == nil || f.Comm != "ssh" || f.FailedConnects != 1 {
		t.Errorf("pid 20: got %+v, want ssh × 1", f)
	}
}

// ── Interface compliance (compile-time check) ────────────────────────────────

var _ probe.Probe = (*tcpconn.Probe)(nil)
var _ probe.CounterProbe = (*tcpconn.Probe)(nil)
