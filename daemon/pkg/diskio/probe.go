// Package diskio implements the Probe interface for block I/O latency tracking.
// It loads the eBPF block_io.o object, reads io_event_t samples from the perf
// ring buffer, and aggregates them into DiskIOData protobuf messages.
package diskio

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

// IOEvent matches the packed C struct io_event_t in ebpf/headers/common.h.
// Raw-buffer layout (36 bytes): PID(4) + Sector(8) + LatencyNs(8) + Comm(16).
type IOEvent struct {
	PID       uint32
	Sector    uint64
	LatencyNs uint64
	Comm      [16]byte
}

const (
	// rawEventSize must match sizeof(struct io_event_t) in common.h.
	rawEventSize = 36

	// ObjectFileName is the compiled eBPF object for block I/O probes.
	ObjectFileName = "ebpf/probes/block_io.o"

	// eventsMapName is the PERF_EVENT_ARRAY map name inside the eBPF object.
	eventsMapName = "io_events"
)

// ── Probe ────────────────────────────────────────────────────────────────────

// Probe implements the probe.Probe interface for disk I/O latency.
type Probe struct {
	mu         sync.Mutex
	loadResult *loader.LoadResult
}

// NewProbe creates a ready-to-use disk I/O probe.
func NewProbe() *Probe {
	return &Probe{}
}

// Name returns the probe identifier used in MetricsSnapshot field routing.
func (p *Probe) Name() string { return "disk_io" }

// ObjectPath returns the filesystem path to the compiled eBPF .o file.
func (p *Probe) ObjectPath() string { return ObjectFileName }

// EventsMapName returns the PERF_EVENT_ARRAY map name inside the eBPF object.
func (p *Probe) EventsMapName() string { return eventsMapName }

// Load opens the eBPF .o, verifies kernel support (BTF, rlimit), and loads the
// collection into the kernel. Returns the collection so the daemon can look up
// the events map and create a perf reader.
func (p *Probe) Load(objPath string) (*ebpf.Collection, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.loadResult != nil {
		return nil, fmt.Errorf("diskio probe: already loaded")
	}

	result, err := loader.Load(objPath)
	if err != nil {
		return nil, fmt.Errorf("diskio probe: %w", err)
	}
	p.loadResult = result
	return result.Collection, nil
}

// Unload tears down the eBPF collection previously loaded by Load.
// It delegates to loader.Unload so attached tracepoint links are detached
// before the collection is closed (links leak the programs otherwise).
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

// EventSize returns the byte size of each raw io_event_t sample.
func (p *Probe) EventSize() int { return rawEventSize }

// NewReader creates a perf.Reader for this probe's events map.
func (p *Probe) NewReader(eventsMap *ebpf.Map, bufferSize int) (*perf.Reader, error) {
	return perf.NewReader(eventsMap, bufferSize)
}

// ── Parse ────────────────────────────────────────────────────────────────────

// Parse decodes a 36-byte perf raw sample into an ioEvent.
func (p *Probe) Parse(rawSample []byte) (interface{}, error) {
	if len(rawSample) < rawEventSize {
		return nil, fmt.Errorf("diskio: short sample: got %d bytes, want %d",
			len(rawSample), rawEventSize)
	}

	var e IOEvent
	e.PID = binary.LittleEndian.Uint32(rawSample[0:4])
	e.Sector = binary.LittleEndian.Uint64(rawSample[4:12])
	e.LatencyNs = binary.LittleEndian.Uint64(rawSample[12:20])
	copy(e.Comm[:], rawSample[20:36])
	return e, nil
}

// ── Aggregate ────────────────────────────────────────────────────────────────

// Aggregate consumes a batch of parsed ioEvents (collected over one aggregation
// window) and returns a *pb.DiskIOData protobuf message. Returns nil when no
// events are present.
func (p *Probe) Aggregate(events []interface{}) proto.Message {
	if len(events) == 0 {
		return nil
	}

	// ── Group by PID ──────────────────────────────────────────────────────
	type procEvents struct {
		comm      string
		latencies []float64 // μs
	}
	procMap := make(map[uint32]*procEvents)

	for _, raw := range events {
		e, ok := raw.(IOEvent)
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

	// ── Compute stats per process ─────────────────────────────────────────
	data := &pb.DiskIOData{}
	for pid, pe := range procMap {
		p50, p99, avg, max := metrics.ComputePercentiles(pe.latencies)
		buckets := metrics.ComputeBuckets(pe.latencies)

		data.Processes = append(data.Processes, &pb.ProcessIOData{
			Pid:            int32(pid),
			Comm:           pe.comm,
			TotalIoCount:   int64(len(pe.latencies)),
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

// defaultBufferSize returns a sensible perf ring buffer size for disk IO events.
// Each io_event_t is 36 bytes; at 100k IOPS the buffer can hold ~100ms of events.
func defaultBufferSize() int { return 4096 * 4096 } // 16 MiB
