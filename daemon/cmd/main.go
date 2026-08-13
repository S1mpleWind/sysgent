// SysGent daemon — the aggregation and streaming layer.
//
// This is the single entry point for the eBPF-based system diagnostic agent.
// It orchestrates one or more Probe instances:
//  1. Load each probe's eBPF object into the kernel.
//  2. Create a perf ring-buffer reader for each.
//  3. Run per-probe goroutines that continuously read raw events.
//  4. Every aggregationTick, swap each probe's event buffer, call
//     Aggregate(), and assemble a MetricsSnapshot containing all probe
//     dimensions.
//  5. The gRPC StreamMetrics RPC sends the latest snapshot to connected
//     clients at their requested interval.
//
// Adding a new probe dimension (CPU, memory, …) is a matter of writing a
// package that satisfies probe.Probe and adding one line to the runners
// slice in main().
package main

import (
	"log"
	"net"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/perf"
	"google.golang.org/grpc"
	"google.golang.org/grpc/reflection"

	pb "github.com/S1mpleWind/sysgent/daemon/api/gen"
	"github.com/S1mpleWind/sysgent/daemon/pkg/alerting"
	"github.com/S1mpleWind/sysgent/daemon/pkg/cpusched"
	"github.com/S1mpleWind/sysgent/daemon/pkg/diskio"
	"github.com/S1mpleWind/sysgent/daemon/pkg/memalloc"
	"github.com/S1mpleWind/sysgent/daemon/pkg/probe"
	"github.com/S1mpleWind/sysgent/daemon/pkg/tcpconn"
)

// ── Constants ─────────────────────────────────────────────────────────────────

const (
	defaultGRPCPort   = ":50051"
	aggregationTick   = 1 * time.Second
	perfBufferSize    = 4096 * 4096 // 16 MiB per CPU
	shutdownTimeout   = 5 * time.Second
)

// ── probeRunner ties a Probe interface to its runtime state ───────────────────

// probeRunner manages the lifetime of a single eBPF probe: the loaded
// collection, perf reader, and the shared event buffer.
type probeRunner struct {
	Probe  probe.Probe
	Coll   *ebpf.Collection
	Reader *perf.Reader

	mu     sync.Mutex
	buffer []interface{} // accumulated parsed events since last tick
}

// runReader is the event-loop goroutine for one probe. It reads raw samples
// from the perf ring buffer, parses them via Probe.Parse, and appends them
// to the shared buffer.
func runReader(r *probeRunner, shutdown *atomic.Bool) {
	for !shutdown.Load() {
		record, err := r.Reader.Read()
		if err != nil {
			if shutdown.Load() {
				return
			}
			log.Printf("[%s] perf read error: %v", r.Probe.Name(), err)
			continue
		}

		if record.LostSamples > 0 {
			log.Printf("[%s] lost %d perf samples", r.Probe.Name(), record.LostSamples)
			continue
		}

		if len(record.RawSample) < r.Probe.EventSize() {
			continue
		}

		event, err := r.Probe.Parse(record.RawSample)
		if err != nil {
			log.Printf("[%s] parse error: %v", r.Probe.Name(), err)
			continue
		}

		r.mu.Lock()
		r.buffer = append(r.buffer, event)
		r.mu.Unlock()
	}
}

// ── gRPC metrics server ──────────────────────────────────────────────────────

type metricsServer struct {
	pb.UnimplementedMetricsServer

	mu       sync.RWMutex
	snapshot *pb.MetricsSnapshot // latest fully aggregated snapshot

	subsMu  sync.Mutex
	subs    map[int64]chan *pb.Alert // alert channels of connected clients
	nextSub int64
}

// SetSnapshot atomically replaces the latest snapshot.
func (s *metricsServer) SetSnapshot(snap *pb.MetricsSnapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.snapshot = snap
}

// register adds a subscriber and returns its id and alert channel.
func (s *metricsServer) register() (int64, chan *pb.Alert) {
	s.subsMu.Lock()
	defer s.subsMu.Unlock()
	s.nextSub++
	id := s.nextSub
	ch := make(chan *pb.Alert, 16)
	if s.subs == nil {
		s.subs = make(map[int64]chan *pb.Alert)
	}
	s.subs[id] = ch
	return id, ch
}

// unregister removes a subscriber and closes its channel. It holds subsMu, as
// does Broadcast, so a closed channel is never sent to.
func (s *metricsServer) unregister(id int64) {
	s.subsMu.Lock()
	defer s.subsMu.Unlock()
	if ch, ok := s.subs[id]; ok {
		delete(s.subs, id)
		close(ch)
	}
}

// Broadcast delivers an alert to every subscriber. Called from the ticker
// goroutine; sends are non-blocking so a slow consumer drops alerts rather
// than stalling the tick. Never calls stream.Send (the handler owns the stream).
func (s *metricsServer) Broadcast(a *pb.Alert) {
	s.subsMu.Lock()
	defer s.subsMu.Unlock()
	for _, ch := range s.subs {
		select {
		case ch <- a:
		default:
		}
	}
}

// StreamMetrics implements the server-streaming RPC. It pushes snapshots on the
// client-requested interval and forwards any anomaly alerts the ticker
// broadcasts, on the same oneof-enveloped stream.
func (s *metricsServer) StreamMetrics(req *pb.StreamRequest, stream pb.Metrics_StreamMetricsServer) error {
	interval := time.Duration(req.IntervalMs) * time.Millisecond
	if interval <= 0 {
		interval = aggregationTick
	}
	id, alertCh := s.register()
	defer s.unregister(id)
	log.Printf("gRPC client connected, interval=%v", interval)

	send := func(msg *pb.ServerMessage) error {
		if err := stream.Send(msg); err != nil {
			log.Printf("gRPC send error: %v", err)
			return err
		}
		return nil
	}

	// Send the first frame immediately (matching the old "first send on
	// connect" behaviour), then let the ticker drive the cadence.
	s.mu.RLock()
	first := s.snapshot
	s.mu.RUnlock()
	if first == nil {
		first = &pb.MetricsSnapshot{TimestampUnixNs: time.Now().UnixNano()}
	}
	if err := send(&pb.ServerMessage{
		Payload: &pb.ServerMessage_Snapshot{Snapshot: first},
	}); err != nil {
		return err
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-stream.Context().Done():
			log.Println("gRPC client disconnected")
			return nil

		case <-ticker.C:
			s.mu.RLock()
			snap := s.snapshot
			s.mu.RUnlock()
			if snap == nil {
				// Empty snapshot heartbeat — stays a snapshot wrapper so the
				// client's "no data yet" contract (HasField('snapshot')) holds.
				snap = &pb.MetricsSnapshot{TimestampUnixNs: time.Now().UnixNano()}
			}
			if err := send(&pb.ServerMessage{
				Payload: &pb.ServerMessage_Snapshot{Snapshot: snap},
			}); err != nil {
				return err
			}

		case alert := <-alertCh:
			if err := send(&pb.ServerMessage{
				Payload: &pb.ServerMessage_Alert{Alert: alert},
			}); err != nil {
				return err
			}
		}
	}
}

// ── Main ──────────────────────────────────────────────────────────────────────

func main() {
	log.SetFlags(log.LstdFlags | log.Lshortfile)
	log.Printf("Hello from Daemon, PID: %d", os.Getpid())

	// ── Register probes ───────────────────────────────────────────────────
	// To add a new probe dimension, create its package and append here.
	runners := []*probeRunner{
		{Probe: diskio.NewProbe()},
		{Probe: cpusched.NewProbe()},
		{Probe: memalloc.NewProbe()},
		{Probe: tcpconn.NewProbe()},
	}

	// ── Load each probe's eBPF object ─────────────────────────────────────
	for _, r := range runners {
		objPath := r.Probe.ObjectPath()
		log.Printf("[%s] loading eBPF from %s ...", r.Probe.Name(), objPath)

		coll, err := r.Probe.Load(objPath)
		if err != nil {
			log.Fatalf("[%s] load failed: %v", r.Probe.Name(), err)
		}
		r.Coll = coll

		// Look up the perf event array map by the name the probe declared.
		eventsMap := coll.Maps[r.Probe.EventsMapName()]
		if eventsMap == nil {
			log.Fatalf("[%s] map %q not found in eBPF object",
				r.Probe.Name(), r.Probe.EventsMapName())
		}

		reader, err := r.Probe.NewReader(eventsMap, perfBufferSize)
		if err != nil {
			log.Fatalf("[%s] failed to create perf reader: %v", r.Probe.Name(), err)
		}
		r.Reader = reader

		log.Printf("[%s] eBPF loaded successfully", r.Probe.Name())
	}
	defer func() {
		for _, r := range runners {
			if r.Reader != nil {
				r.Reader.Close()
			}
			r.Probe.Unload(r.Coll)
		}
	}()

	// ── Start gRPC server ────────────────────────────────────────────────
	grpcAddr := defaultGRPCPort
	if len(os.Args) > 1 {
		grpcAddr = ":" + os.Args[1]
	}

	lis, err := net.Listen("tcp", grpcAddr)
	if err != nil {
		log.Fatalf("failed to listen on %s: %v", grpcAddr, err)
	}

	srv := &metricsServer{}
	grpcServer := grpc.NewServer()
	pb.RegisterMetricsServer(grpcServer, srv)
	reflection.Register(grpcServer)

	go func() {
		log.Printf("gRPC server listening on %s", grpcAddr)
		if err := grpcServer.Serve(lis); err != nil {
			log.Fatalf("gRPC server error: %v", err)
		}
	}()

	// ── Start perf event reader goroutines ────────────────────────────────
	var shutdown atomic.Bool
	for _, r := range runners {
		go runReader(r, &shutdown)
	}

	// ── Aggregation ticker ───────────────────────────────────────────────
	ticker := time.NewTicker(aggregationTick)
	defer ticker.Stop()

	// Active anomaly detector. Evaluates each assembled snapshot and
	// broadcasts transition alerts to connected clients without a query.
	detector := alerting.New(nil)

	go func() {
		for range ticker.C {
			if shutdown.Load() {
				return
			}

			snap := &pb.MetricsSnapshot{
				TimestampUnixNs: time.Now().UnixNano(),
			}

			for _, r := range runners {
				// Swap out the accumulated buffer.
				r.mu.Lock()
				events := r.buffer
				r.buffer = nil
				r.mu.Unlock()

				if len(events) == 0 {
					continue
				}

				msg := r.Probe.Aggregate(events)
				if msg == nil {
					continue
				}

				// Route the probe's aggregate to the correct field
				// on MetricsSnapshot based on its Go type.
				switch m := msg.(type) {
				case *pb.DiskIOData:
					snap.DiskIo = m
				case *pb.CPUSchedData:
					snap.Cpu = m
				case *pb.MemData:
					// The memory probe can populate MemData from either path
					// (reclaim latency via perf, alloc counts via map), so
					// merge sub-fields instead of overwriting.
					if snap.Mem == nil {
						snap.Mem = m
					} else {
						snap.Mem.Reclaim = append(snap.Mem.Reclaim, m.Reclaim...)
						snap.Mem.Allocs = append(snap.Mem.Allocs, m.Allocs...)
					}
				case *pb.NetData:
					// TCP connect latency flows only through the perf ring
					// (no counter map), so plain assignment is enough.
					snap.Net = m
				default:
					log.Printf("[%s] unknown aggregate type %T, skipping",
						r.Probe.Name(), msg)
				}
			}

			// Merge in-kernel counters (probes implementing probe.CounterProbe).
			// These are drained each tick regardless of whether the perf ring
			// produced any events, so they flow even when the latency signal is
			// quiet (e.g. a healthy system with no direct reclaim).
			for _, r := range runners {
				cp, ok := r.Probe.(probe.CounterProbe)
				if !ok {
					continue
				}
				msg := cp.AggregateCounters()
				if msg == nil {
					continue
				}
				switch m := msg.(type) {
				case *pb.MemData:
					if snap.Mem == nil {
						snap.Mem = m
					} else {
						snap.Mem.Reclaim = append(snap.Mem.Reclaim, m.Reclaim...)
						snap.Mem.Allocs = append(snap.Mem.Allocs, m.Allocs...)
					}
				default:
					log.Printf("[%s] unknown counter aggregate type %T, skipping",
						r.Probe.Name(), msg)
				}
			}

			srv.SetSnapshot(snap)

			// Detect anomalies on the assembled snapshot and push transition
			// alerts to all connected clients (no client query required).
			for _, a := range detector.Evaluate(snap) {
				srv.Broadcast(a)
			}
		}
	}()

	// ── Wait for shutdown signal ─────────────────────────────────────────
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig

	log.Println("Shutting down gracefully...")
	shutdown.Store(true)

	// Give the goroutines a moment to notice the flag.
	done := make(chan struct{})
	go func() {
		grpcServer.GracefulStop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(shutdownTimeout):
		log.Println("Shutdown timed out, forcing stop")
		grpcServer.Stop()
	}

	log.Println("Daemon stopped")
}
