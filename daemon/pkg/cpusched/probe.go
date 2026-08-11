// Package cpusched implements the Probe interface for CPU scheduling-latency
// tracking. It loads the eBPF cpu_sched.o object, reads sched_event_t samples
// from the perf ring buffer, and aggregates them into CPUSchedData protobuf
// messages. Latency is the wakeup→run queueing delay (like BCC runqlat).
package cpusched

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

// SchedEvent matches the packed C struct sched_event_t in ebpf/headers/common.h.
// Raw-buffer layout (32 bytes): PID(4) + CPU(4) + LatencyNs(8) + Comm(16).
type SchedEvent struct {
	PID       uint32
	CPU       uint32
	LatencyNs uint64
	Comm      [16]byte
}

const (
	// rawEventSize must match sizeof(struct sched_event_t) in common.h.
	rawEventSize = 32

	// ObjectFileName is the compiled eBPF object for CPU scheduling probes.
	ObjectFileName = "ebpf/probes/cpu_sched.o"

	// eventsMapName is the PERF_EVENT_ARRAY map name inside the eBPF object.
	eventsMapName = "sched_events"
)

// ── Probe ────────────────────────────────────────────────────────────────────

// Probe implements the probe.Probe interface for CPU scheduling latency.
type Probe struct {
	mu         sync.Mutex
	loadResult *loader.LoadResult
}

// NewProbe creates a ready-to-use CPU scheduling probe.
func NewProbe() *Probe {
	return &Probe{}
}

// Name returns the probe identifier used in MetricsSnapshot field routing.
func (p *Probe) Name() string { return "cpu_sched" }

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
		return nil, fmt.Errorf("cpusched probe: already loaded")
	}

	result, err := loader.Load(objPath)
	if err != nil {
		return nil, fmt.Errorf("cpusched probe: %w", err)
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

// EventSize returns the byte size of each raw sched_event_t sample.
func (p *Probe) EventSize() int { return rawEventSize }

// NewReader creates a perf.Reader for this probe's events map.
func (p *Probe) NewReader(eventsMap *ebpf.Map, bufferSize int) (*perf.Reader, error) {
	return perf.NewReader(eventsMap, bufferSize)
}

// ── Parse ────────────────────────────────────────────────────────────────────

// Parse decodes a 32-byte perf raw sample into a SchedEvent.
func (p *Probe) Parse(rawSample []byte) (interface{}, error) {
	if len(rawSample) < rawEventSize {
		return nil, fmt.Errorf("cpusched: short sample: got %d bytes, want %d",
			len(rawSample), rawEventSize)
	}

	var e SchedEvent
	e.PID = binary.LittleEndian.Uint32(rawSample[0:4])
	e.CPU = binary.LittleEndian.Uint32(rawSample[4:8])
	e.LatencyNs = binary.LittleEndian.Uint64(rawSample[8:16])
	copy(e.Comm[:], rawSample[16:32])
	return e, nil
}

// ── Aggregate ────────────────────────────────────────────────────────────────

// Aggregate consumes a batch of parsed SchedEvents (collected over one
// aggregation window) and returns a *pb.CPUSchedData protobuf message.
// Events are grouped by TID (thread id), unlike the IO probe's TGID grouping.
// Returns nil when no events are present.
func (p *Probe) Aggregate(events []interface{}) proto.Message {
	if len(events) == 0 {
		return nil
	}

	// ── Group by TID ───────────────────────────────────────────────────────
	type procEvents struct {
		comm      string
		latencies []float64 // μs
	}
	procMap := make(map[uint32]*procEvents)

	for _, raw := range events {
		e, ok := raw.(SchedEvent)
		if !ok {
			continue
		}
		latUs := float64(e.LatencyNs) / 1000.0 // ns → μs

		// Null-terminated string handling
		comm := string(e.Comm[:])
		for i, c := range comm {
			if c == 0 {
				comm = comm[:i]
				break
			}
		}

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

	// ── Compute stats per thread ───────────────────────────────────────────
	data := &pb.CPUSchedData{}
	for pid, pe := range procMap {
		p50, p99, avg, max := metrics.ComputePercentiles(pe.latencies)
		buckets := metrics.ComputeSchedBuckets(pe.latencies)

		data.Processes = append(data.Processes, &pb.ProcessSchedData{
			Pid:            int32(pid),
			Comm:           pe.comm,
			TotalWakeups:   int64(len(pe.latencies)),
			P50LatencyUs:   p50,
			P99LatencyUs:   p99,
			AvgLatencyUs:   avg,
			MaxLatencyUs:   max,
			LatencyBuckets: buckets,
		})
	}
	return data
}
