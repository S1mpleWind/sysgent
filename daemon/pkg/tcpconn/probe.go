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
// This dimension has only the perf-ring path — the network probe has no
// in-kernel counter map, so it does NOT implement probe.CounterProbe.
package tcpconn

import (
	"encoding/binary"
	"fmt"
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
// Raw-buffer layout (32 bytes): PID(4) + CPU(4) + LatencyNs(8) + Comm(16).
type NetEvent struct {
	PID       uint32
	CPU       uint32
	LatencyNs uint64
	Comm      [16]byte
}

const (
	// rawEventSize must match sizeof(struct net_event_t) in common.h.
	rawEventSize = 32

	// ObjectFileName is the compiled eBPF object for the TCP probe.
	ObjectFileName = "ebpf/probes/tcp_connect.o"

	// eventsMapName is the PERF_EVENT_ARRAY map for connect-latency events.
	// Coupled to the C map declaration in tcp_connect.c.
	eventsMapName = "tcp_events"
)

// ── Probe ────────────────────────────────────────────────────────────────────

// Probe implements probe.Probe (perf path only — no counter map).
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

// Parse decodes a 32-byte perf raw sample into a NetEvent.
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
	return e, nil
}

// ── Aggregate ─────────────────────────────────────────────────────────────────

// Aggregate consumes a batch of parsed NetEvents (collected over one
// aggregation window) and returns a *pb.NetData protobuf message whose
// Connects field is populated. Events are grouped by process TGID. Returns nil
// when no events are present.
func (p *Probe) Aggregate(events []interface{}) proto.Message {
	if len(events) == 0 {
		return nil
	}

	// ── Group by PID ───────────────────────────────────────────────────────
	type procEvents struct {
		comm      string
		latencies []float64 // μs
	}
	procMap := make(map[uint32]*procEvents)

	for _, raw := range events {
		e, ok := raw.(NetEvent)
		if !ok {
			continue
		}
		latUs := float64(e.LatencyNs) / 1000.0 // ns → μs
		comm := DecodeComm(e.Comm)

		pe, exists := procMap[e.PID]
		if !exists {
			pe = &procEvents{comm: comm}
			procMap[e.PID] = pe
		}
		pe.latencies = append(pe.latencies, latUs)
	}

	// No valid events parsed — return nil so the daemon omits this dimension.
	if len(procMap) == 0 {
		return nil
	}

	// ── Compute stats per process ──────────────────────────────────────────
	data := &pb.NetData{}
	for pid, pe := range procMap {
		p50, p99, avg, max := metrics.ComputePercentiles(pe.latencies)
		buckets := metrics.ComputeNetBuckets(pe.latencies)

		data.Connects = append(data.Connects, &pb.ProcessNetConnect{
			Pid:            int32(pid),
			Comm:           pe.comm,
			TotalConnects:  int64(len(pe.latencies)),
			P50LatencyUs:   p50,
			P99LatencyUs:   p99,
			AvgLatencyUs:   avg,
			MaxLatencyUs:   max,
			LatencyBuckets: buckets,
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
