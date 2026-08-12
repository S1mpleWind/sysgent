// Package memalloc implements the Probe interface for memory-pressure tracking.
//
// Unlike the IO and CPU probes, this probe carries TWO signals with different
// transport paths:
//
//  1. Direct-reclaim latency travels through the perf ring (mem_event_t,
//     32 bytes) and is aggregated per process — same as block_io / cpu_sched.
//  2. Page-allocation counts are accumulated IN-KERNEL in the alloc_counts
//     hash map (kmem/mm_page_alloc fires on every allocation, far too hot for
//     the perf ring) and drained once per aggregation tick. The probe satisfies
//     probe.CounterProbe so the daemon calls AggregateCounters each tick.
package memalloc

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

// MemEvent matches the packed C struct mem_event_t in ebpf/headers/common.h.
// Raw-buffer layout (32 bytes): PID(4) + CPU(4) + LatencyNs(8) + Comm(16).
type MemEvent struct {
	PID       uint32
	CPU       uint32
	LatencyNs uint64
	Comm      [16]byte
}

const (
	// rawEventSize must match sizeof(struct mem_event_t) in common.h.
	rawEventSize = 32

	// ObjectFileName is the compiled eBPF object for memory probes.
	ObjectFileName = "ebpf/probes/mem_alloc.o"

	// eventsMapName is the PERF_EVENT_ARRAY map for reclaim-latency events.
	eventsMapName = "reclaim_events"

	// countersMapName is the HASH map holding in-kernel page-allocation
	// counters (pid → alloc_count_t). Coupled to the C map declaration.
	countersMapName = "alloc_counts"
)

// allocCountValue mirrors struct alloc_count_t (24 bytes) in common.h:
// [0:8] count, [8:24] comm.
type allocCountValue struct {
	Count uint64
	Comm  [16]byte
}

// AllocEntry is one drained (key, value) pair from the alloc_counts map.
type AllocEntry struct {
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

// NewProbe creates a ready-to-use memory probe.
func NewProbe() *Probe {
	return &Probe{}
}

// Name returns the probe identifier used in MetricsSnapshot field routing.
func (p *Probe) Name() string { return "mem" }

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
		return nil, fmt.Errorf("memalloc probe: already loaded")
	}

	result, err := loader.Load(objPath)
	if err != nil {
		return nil, fmt.Errorf("memalloc probe: %w", err)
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

// EventSize returns the byte size of each raw mem_event_t sample.
func (p *Probe) EventSize() int { return rawEventSize }

// NewReader creates a perf.Reader for this probe's events map.
func (p *Probe) NewReader(eventsMap *ebpf.Map, bufferSize int) (*perf.Reader, error) {
	return perf.NewReader(eventsMap, bufferSize)
}

// ── Parse ────────────────────────────────────────────────────────────────────

// Parse decodes a 32-byte perf raw sample into a MemEvent.
func (p *Probe) Parse(rawSample []byte) (interface{}, error) {
	if len(rawSample) < rawEventSize {
		return nil, fmt.Errorf("memalloc: short sample: got %d bytes, want %d",
			len(rawSample), rawEventSize)
	}

	var e MemEvent
	e.PID = binary.LittleEndian.Uint32(rawSample[0:4])
	e.CPU = binary.LittleEndian.Uint32(rawSample[4:8])
	e.LatencyNs = binary.LittleEndian.Uint64(rawSample[8:16])
	copy(e.Comm[:], rawSample[16:32])
	return e, nil
}

// ── Aggregate (perf path: direct-reclaim latency) ────────────────────────────

// Aggregate consumes a batch of parsed MemEvents (collected over one
// aggregation window) and returns a *pb.MemData protobuf message whose Reclaim
// field is populated. Events are grouped by process TGID. Returns nil when no
// events are present.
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
		e, ok := raw.(MemEvent)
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
	data := &pb.MemData{}
	for pid, pe := range procMap {
		p50, p99, avg, max := metrics.ComputePercentiles(pe.latencies)
		buckets := metrics.ComputeMemBuckets(pe.latencies)

		data.Reclaim = append(data.Reclaim, &pb.ProcessReclaimData{
			Pid:            int32(pid),
			Comm:           pe.comm,
			TotalReclaims:  int64(len(pe.latencies)),
			P50LatencyUs:   p50,
			P99LatencyUs:   p99,
			AvgLatencyUs:   avg,
			MaxLatencyUs:   max,
			LatencyBuckets: buckets,
		})
	}
	return data
}

// ── AggregateCounters (CounterProbe path: page-allocation counts) ────────────

// AggregateCounters drains the alloc_counts map — reading every (pid, count,
// comm) entry and then deleting it so counts accumulate per aggregation window
// — and returns a *pb.MemData whose Allocs field is populated. Returns nil
// when the map is empty or unavailable.
//
// Deleting during iteration is unsafe (see cilium/ebpf MapIterator), so keys
// are collected first and deleted only after the full iteration completes. A
// daemon crash between read and delete at most carries counts into one extra
// window; correctness is unaffected.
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

	var entries []AllocEntry
	var key uint32
	var value allocCountValue
	it := m.Iterate()
	for it.Next(&key, &value) {
		entries = append(entries, AllocEntry{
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

	return BuildAllocProto(entries)
}

// BuildAllocProto converts drained alloc_counts entries into a *pb.MemData
// whose Allocs field is populated. Returns nil when no entries exist.
func BuildAllocProto(entries []AllocEntry) proto.Message {
	if len(entries) == 0 {
		return nil
	}
	data := &pb.MemData{}
	for _, e := range entries {
		data.Allocs = append(data.Allocs, &pb.ProcessAllocData{
			Pid:        int32(e.Pid),
			Comm:       e.Comm,
			AllocCount: int64(e.Count),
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
