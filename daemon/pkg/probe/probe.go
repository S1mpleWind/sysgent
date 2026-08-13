// Package probe defines the common interface that each eBPF probe type must
// implement. The daemon orchestrator (main.go) uses this interface to load,
// read, and aggregate events from any probe type uniformly. Adding a new
// probe dimension (CPU, memory, network, …) means writing one package that
// satisfies Probe and registering it in main.go — the orchestration loop
// stays unchanged.
package probe

import (
	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/perf"
	"google.golang.org/protobuf/proto"
)

// Probe is the contract between a single eBPF probe type and the daemon's
// event loop. Each Probe handles its own eBPF object, map layout, binary
// parsing, and window aggregation.
type Probe interface {
	// Name returns a short, unique identifier for this probe type, used
	// for logging and internal routing (e.g. "disk_io", "cpu_sched").
	Name() string

	// ObjectPath returns the filesystem path to the compiled eBPF .o file.
	ObjectPath() string

	// EventsMapName returns the name of the PERF_EVENT_ARRAY map inside
	// the eBPF object from which raw samples are read.
	EventsMapName() string

	// Load opens the .o file, loads it into the kernel, and returns the
	// resulting eBPF Collection. The caller takes ownership of the
	// collection and calls Unload on shutdown.
	Load(objPath string) (*ebpf.Collection, error)

	// Unload tears down an eBPF collection previously returned by Load.
	Unload(coll *ebpf.Collection)

	// EventSize returns the byte size of each raw sample in the perf ring
	// buffer. The daemon uses this to validate record length before parsing.
	EventSize() int

	// Parse decodes a raw perf ring-buffer sample into a structured event.
	// The returned value is later passed to Aggregate as part of a batch.
	Parse(rawSample []byte) (interface{}, error)

	// Aggregate consumes a batch of parsed events (collected over one
	// aggregation window) and returns a protobuf message ready to be
	// attached to a MetricsSnapshot. Returns nil when no events exist.
	Aggregate(events []interface{}) proto.Message

	// NewReader creates a perf.Reader for this probe's events map.
	// Exposed so the daemon can share the same perf setup logic for all probes.
	NewReader(eventsMap *ebpf.Map, bufferSize int) (*perf.Reader, error)
}

// CounterProbe is an optional extension for probes that accumulate counters
// in-kernel (e.g. memory page-allocation counts) instead of emitting every
// event through the perf ring. The daemon calls AggregateCounters once per
// aggregation tick — regardless of whether the perf ring produced any events —
// and merges the returned message into the MetricsSnapshot.
type CounterProbe interface {
	AggregateCounters() proto.Message
}

// DefaultPerfBufferSize is a reasonable ring-buffer size for most probes.
// Override per-probe if the event rate is expected to be very high.
const DefaultPerfBufferSize = 4096 * 4096 // 16 MiB per CPU
