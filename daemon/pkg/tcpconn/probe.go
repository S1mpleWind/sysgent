// Package tcpconn implements the Probe interface for TCP connect-latency
// tracking (Phase 4).
//
// The eBPF probe (ebpf/probes/tcp_connect.c) times client-side TCP connection
// establishment: a socket entering SYN_SENT (connect() called) records a
// start keyed by the socket pointer, and leaving SYN_SENT into ESTABLISHED
// computes the handshake duration. Only successful connects are measured; a
// failed connect just clears the pending start in-kernel.
//
// pid/comm are captured in-kernel at the SYN_SENT transition and carried in
// the net_event_t, because at ESTABLISHED the SYN-ACK is processed in
// softirq/bottom-half context where the current task may not be the process
// that called connect().
//
// This dimension has TWO data paths (like memalloc):
//   - the perf ring times successful connects (net_event_t, 52 bytes) and
//     groups them by "process × target address" (dport/family/daddr);
//   - an in-kernel counter map (conn_fail_counts) accumulates failed connects
//     (SYN_SENT leaving to non-ESTABLISHED); drained each tick via
//     probe.CounterProbe.
package tcpconn

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"sort"
	"sync"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/perf"
	"google.golang.org/protobuf/proto"

	pb "github.com/S1mpleWind/sysgent/daemon/api/gen"
	"github.com/S1mpleWind/sysgent/daemon/pkg/loader"
	"github.com/S1mpleWind/sysgent/daemon/pkg/metrics"
)

// ── Types ────────────────────────────────────────────────────────────────────

// NetEvent matches the packed C struct net_event_t in ebpf/headers/common.h.
// Raw-buffer layout (52 bytes): PID(4) + CPU(4) + LatencyNs(8) + Comm(16) +
// Dport(2) + Family(2) + Daddr(16). Daddr is a 16-byte union: host-order IPv4
// in [0:4] (family 2, rest zero) or the full network-order IPv6 (family 10).
type NetEvent struct {
	PID       uint32
	CPU       uint32
	LatencyNs uint64
	Comm      [16]byte
	Dport     uint16    // target port, host order
	Family    uint16    // 2=AF_INET, 10=AF_INET6
	Daddr     [16]byte  // v4 host-order in [0:4]; v6 full 16 bytes (network order)
}

const (
	// rawEventSize must match sizeof(struct net_event_t) in common.h.
	rawEventSize = 52

	// ObjectFileName is the compiled eBPF object for the TCP probe.
	ObjectFileName = "ebpf/probes/tcp_connect.o"

	// eventsMapName is the PERF_EVENT_ARRAY map for connect-latency events.
	// Coupled to the C map declaration in tcp_connect.c.
	eventsMapName = "tcp_events"

	// countersMapName is the HASH map holding in-kernel failed-connect
	// counters (TGID → conn_fail_count_t). Coupled to the C map declaration.
	countersMapName = "conn_fail_counts"
)

// connFailCountValue mirrors struct conn_fail_count_t (24 bytes) in common.h:
// [0:8] count, [8:24] comm.
type connFailCountValue struct {
	Count uint64
	Comm  [16]byte
}

// FailEntry is one drained (key, value) pair from the conn_fail_counts map.
type FailEntry struct {
	Pid   uint32
	Count uint64
	Comm  string
}

// ── Probe ────────────────────────────────────────────────────────────────────

// Probe implements probe.Probe (perf path) and probe.CounterProbe (map path).
type Probe struct {
	mu         sync.Mutex
	loadResult *loader.LoadResult
}

// NewProbe creates a ready-to-use TCP connect probe.
func NewProbe() *Probe {
	return &Probe{}
}

// Name returns the probe identifier used in MetricsSnapshot field routing.
func (p *Probe) Name() string { return "net" }

// ObjectPath returns the filesystem path to the compiled eBPF .o file.
func (p *Probe) ObjectPath() string { return ObjectFileName }

// EventsMapName returns the PERF_EVENT_ARRAY map name inside the eBPF object.
func (p *Probe) EventsMapName() string { return eventsMapName }

// Load opens the eBPF .o, verifies kernel support (BTF, rlimit), and loads the
// collection into the kernel, attaching its tracepoint programs.
func (p *Probe) Load(objPath string) (*ebpf.Collection, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.loadResult != nil {
		return nil, fmt.Errorf("tcpconn probe: already loaded")
	}

	result, err := loader.Load(objPath)
	if err != nil {
		return nil, fmt.Errorf("tcpconn probe: %w", err)
	}
	p.loadResult = result
	return result.Collection, nil
}

// Unload tears down the eBPF collection previously loaded by Load.
// Delegates to loader.Unload so attached tracepoint links are detached.
func (p *Probe) Unload(coll *ebpf.Collection) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.loadResult != nil {
		loader.Unload(p.loadResult)
		p.loadResult = nil
		return
	}
	if coll != nil {
		coll.Close() // fallback: no loader result to unwind, close directly
	}
}

// EventSize returns the byte size of each raw net_event_t sample.
func (p *Probe) EventSize() int { return rawEventSize }

// NewReader creates a perf.Reader for this probe's events map.
func (p *Probe) NewReader(eventsMap *ebpf.Map, bufferSize int) (*perf.Reader, error) {
	return perf.NewReader(eventsMap, bufferSize)
}

// ── Parse ────────────────────────────────────────────────────────────────────

// Parse decodes a 52-byte perf raw sample into a NetEvent.
func (p *Probe) Parse(rawSample []byte) (interface{}, error) {
	if len(rawSample) < rawEventSize {
		return nil, fmt.Errorf("tcpconn: short sample: got %d bytes, want %d",
			len(rawSample), rawEventSize)
	}

	var e NetEvent
	e.PID = binary.LittleEndian.Uint32(rawSample[0:4])
	e.CPU = binary.LittleEndian.Uint32(rawSample[4:8])
	e.LatencyNs = binary.LittleEndian.Uint64(rawSample[8:16])
	copy(e.Comm[:], rawSample[16:32])
	e.Dport = binary.LittleEndian.Uint16(rawSample[32:34])
	e.Family = binary.LittleEndian.Uint16(rawSample[34:36])
	copy(e.Daddr[:], rawSample[36:52])
	return e, nil
}

// ── Aggregate ─────────────────────────────────────────────────────────────────

// Aggregate consumes a batch of parsed NetEvents (collected over one
// aggregation window) and returns a *pb.NetData protobuf message whose
// Connects field is populated. Events are grouped by "process TGID × target
// address (daddr + dport)" — one row per (process, target), so a process
// connecting to several hosts/ports appears once per target. Rows are sorted
// by (pid, daddr, dport) for deterministic output. Returns nil when no events
// are present.
func (p *Probe) Aggregate(events []interface{}) proto.Message {
	if len(events) == 0 {
		return nil
	}

	// ── Group by (PID, target) ─────────────────────────────────────────────
	type targetKey struct {
		pid   uint32
		family uint16
		daddr [16]byte // v4 host-order in [0:4]; v6 full network-order bytes
		dport uint16
	}
	type targetEvents struct {
		comm      string
		family    uint16
		latencies []float64 // μs
	}
	targetMap := make(map[targetKey]*targetEvents)

	for _, raw := range events {
		e, ok := raw.(NetEvent)
		if !ok {
			continue
		}
		latUs := float64(e.LatencyNs) / 1000.0 // ns → μs
		comm := DecodeComm(e.Comm)

		key := targetKey{pid: e.PID, family: e.Family, daddr: e.Daddr, dport: e.Dport}
		te, exists := targetMap[key]
		if !exists {
			te = &targetEvents{comm: comm, family: e.Family}
			targetMap[key] = te
		}
		te.latencies = append(te.latencies, latUs)
	}

	// No valid events parsed — return nil so the daemon omits this dimension.
	if len(targetMap) == 0 {
		return nil
	}

	// ── Compute stats per (process, target) ────────────────────────────────
	data := &pb.NetData{}
	for key, te := range targetMap {
		p50, p99, avg, max := metrics.ComputePercentiles(te.latencies)
		buckets := metrics.ComputeNetBuckets(te.latencies)

		conn := &pb.ProcessNetConnect{
			Pid:            int32(key.pid),
			Comm:           te.comm,
			TotalConnects:  int64(len(te.latencies)),
			P50LatencyUs:   p50,
			P99LatencyUs:   p99,
			AvgLatencyUs:   avg,
			MaxLatencyUs:   max,
			LatencyBuckets: buckets,
			TargetAddr:     binary.LittleEndian.Uint32(key.daddr[0:4]),
			TargetFamily:   uint32(te.family),
			TargetPort:     uint32(key.dport),
		}
		if te.family == 10 { // AF_INET6: full 128-bit target (network order)
			conn.TargetAddrV6 = key.daddr[:]
		}
		data.Connects = append(data.Connects, conn)
	}

	// Deterministic output for the agent table and tests. v4 targets keep
	// numeric order on the host-order uint32; v6 targets compare their full
	// 16-byte address.
	sort.Slice(data.Connects, func(i, j int) bool {
		a, b := data.Connects[i], data.Connects[j]
		if a.Pid != b.Pid {
			return a.Pid < b.Pid
		}
		if a.TargetFamily != b.TargetFamily {
			return a.TargetFamily < b.TargetFamily
		}
		if a.TargetFamily == 2 {
			if a.TargetAddr != b.TargetAddr {
				return a.TargetAddr < b.TargetAddr
			}
		} else if cmp := bytes.Compare(a.TargetAddrV6, b.TargetAddrV6); cmp != 0 {
			return cmp < 0
		}
		return a.TargetPort < b.TargetPort
	})
	return data
}

// ── AggregateCounters (CounterProbe path: failed-connect counts) ─────────────

// AggregateCounters drains the conn_fail_counts map — reading every (TGID,
// count, comm) entry and then deleting it so counts accumulate per aggregation
// window — and returns a *pb.NetData whose Failures field is populated.
// Returns nil when the map is empty or unavailable. Same read-then-delete
// pattern as memalloc.AggregateCounters; the map is the only in-kernel state,
// so this needs no events in the perf ring to report failures.
func (p *Probe) AggregateCounters() proto.Message {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.loadResult == nil || p.loadResult.Collection == nil {
		return nil
	}
	m := p.loadResult.Collection.Maps[countersMapName]
	if m == nil {
		return nil
	}

	var entries []FailEntry
	var key uint32
	var value connFailCountValue
	it := m.Iterate()
	for it.Next(&key, &value) {
		entries = append(entries, FailEntry{
			Pid:   key,
			Count: value.Count,
			Comm:  DecodeComm(value.Comm),
		})
	}
	if err := it.Err(); err != nil {
		// Aborted iteration (e.g. concurrent update) — skip this window's
		// counts rather than deleting only part of them.
		return nil
	}

	for _, e := range entries {
		k := e.Pid
		_ = m.Delete(&k) // best-effort; a missed delete is drained next tick
	}

	return BuildFailuresProto(entries)
}

// BuildFailuresProto converts drained conn_fail_counts entries into a
// *pb.NetData whose Failures field is populated. Returns nil when no entries
// exist.
func BuildFailuresProto(entries []FailEntry) proto.Message {
	if len(entries) == 0 {
		return nil
	}
	data := &pb.NetData{}
	for _, e := range entries {
		data.Failures = append(data.Failures, &pb.ProcessNetFailure{
			Pid:            int32(e.Pid),
			Comm:           e.Comm,
			FailedConnects: int64(e.Count),
		})
	}
	return data
}

// ── Helpers ──────────────────────────────────────────────────────────────────

// DecodeComm converts a null-terminated C char array to a Go string.
func DecodeComm(comm [16]byte) string {
	for i, c := range comm {
		if c == 0 {
			return string(comm[:i])
		}
	}
	return string(comm[:])
}
