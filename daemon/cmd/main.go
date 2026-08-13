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
	"errors"
	"fmt"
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
	"google.golang.org/grpc/keepalive"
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
	defaultGRPCPort = ":50051"
	aggregationTick = 1 * time.Second
	perfBufferSize  = 4096 * 4096 // 16 MiB per CPU
	shutdownTimeout = 5 * time.Second

	// maxBufferedEvents caps a probe's in-tick event buffer. A misbehaving
	// high-rate probe (or a stalled aggregation tick) must not grow memory
	// without bound; once full, new events are dropped until the next tick.
	maxBufferedEvents = 100_000

	// readErrorBackoffWindow is how many consecutive perf read errors must pile
	// up before runReader starts sleeping between retries (a tight-spin guard).
	readErrorBackoffWindow = 10
	readBackoffStart       = 100 * time.Millisecond
	readBackoffMax         = time.Second
)

// ── probeRunner ties a Probe interface to its runtime state ───────────────────

// probeRunner manages the lifetime of a single eBPF probe: the loaded
// collection, perf reader, and the shared event buffer. A probe whose load or
// reader setup fails is marked disabled (enabled=false) so the rest of the
// daemon keeps running without it.
type probeRunner struct {
	Probe  probe.Probe
	Coll   *ebpf.Collection
	Reader *perf.Reader

	enabled bool // set false if this probe failed to start; its goroutines skip it

	mu              sync.Mutex
	buffer          []interface{} // accumulated parsed events since last tick
	lastOverflowLog time.Time     // throttle buffer-full / short-sample logs
	lastShortSample time.Time
}

// runReader is the event-loop goroutine for one probe. It reads raw samples
// from the perf ring buffer, parses them via Probe.Parse, and appends them
// to the shared buffer.
//
// Robustness: consecutive read errors back off (a hard error on the perf fd
// would otherwise tight-spin the loop); the buffer is capped at
// maxBufferedEvents so an over-producing probe cannot grow memory without
// bound; short-sample and overflow logs are throttled to once a minute so a
// persistent condition cannot flood the log.
func runReader(r *probeRunner, shutdown *atomic.Bool) {
	readErrors := 0
	backoff := readBackoffStart
	for !shutdown.Load() {
		record, err := r.Reader.Read()
		if err != nil {
			if shutdown.Load() {
				return
			}
			readErrors++
			if readErrors > readErrorBackoffWindow {
				log.Printf("[%s] perf read error: %v (backing off %v)",
					r.Probe.Name(), err, backoff)
				if !shutdown.Load() {
					time.Sleep(backoff)
				}
				backoff = min(backoff*2, readBackoffMax)
				continue
			}
			log.Printf("[%s] perf read error: %v", r.Probe.Name(), err)
			continue
		}

		// A successful read resets both the error count and the backoff.
		readErrors = 0
		backoff = readBackoffStart

		if record.LostSamples > 0 {
			log.Printf("[%s] lost %d perf samples", r.Probe.Name(), record.LostSamples)
			continue
		}

		if len(record.RawSample) < r.Probe.EventSize() {
			if time.Since(r.lastShortSample) > time.Minute {
				log.Printf("[%s] dropped short sample: %d bytes < %d bytes",
					r.Probe.Name(), len(record.RawSample), r.Probe.EventSize())
				r.lastShortSample = time.Now()
			}
			continue
		}

		event, err := r.Probe.Parse(record.RawSample)
		if err != nil {
			log.Printf("[%s] parse error: %v", r.Probe.Name(), err)
			continue
		}

		r.mu.Lock()
		if len(r.buffer) >= maxBufferedEvents {
			// Buffer full — drop rather than grow without bound. The
			// aggregation tick will drain whatever accumulated next tick.
			if time.Since(r.lastOverflowLog) > time.Minute {
				log.Printf("[%s] event buffer full (%d events), dropping new events",
					r.Probe.Name(), maxBufferedEvents)
				r.lastOverflowLog = time.Now()
			}
		} else {
			r.buffer = append(r.buffer, event)
		}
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
//
// A panic in one handler is recovered here so it logs and returns an error
// (the client reconnects) instead of crashing the daemon; gRPC's per-call
// recovery would contain the panic, but this guarantees the unregister defer
// above has run before the error surfaces.
func (s *metricsServer) StreamMetrics(req *pb.StreamRequest, stream pb.Metrics_StreamMetricsServer) (err error) {
	defer func() {
		if p := recover(); p != nil {
			log.Printf("StreamMetrics handler panic: %v", p)
			err = fmt.Errorf("internal error: %v", p)
		}
	}()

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
		{Probe: diskio.NewProbe(), enabled: true},
		{Probe: cpusched.NewProbe(), enabled: true},
		{Probe: memalloc.NewProbe(), enabled: true},
		{Probe: tcpconn.NewProbe(), enabled: true},
	}

	// ── Load each probe's eBPF object ─────────────────────────────────────
	// A probe that fails to load (missing .o, unsupported kernel, BTF absent)
	// is disabled rather than fatal: the daemon keeps running and serving the
	// dimensions that did load. The agent sees the missing dimension as "no
	// data" and the log names the exact failure.
	for _, r := range runners {
		objPath := r.Probe.ObjectPath()
		log.Printf("[%s] loading eBPF from %s ...", r.Probe.Name(), objPath)

		coll, err := r.Probe.Load(objPath)
		if err != nil {
			log.Printf("[%s] probe disabled: load failed: %v", r.Probe.Name(), err)
			r.enabled = false
			continue
		}
		r.Coll = coll

		// Look up the perf event array map by the name the probe declared.
		eventsMap := coll.Maps[r.Probe.EventsMapName()]
		if eventsMap == nil {
			log.Printf("[%s] probe disabled: map %q not found in eBPF object",
				r.Probe.Name(), r.Probe.EventsMapName())
			r.enabled = false
			continue
		}

		reader, err := r.Probe.NewReader(eventsMap, perfBufferSize)
		if err != nil {
			log.Printf("[%s] probe disabled: failed to create perf reader: %v",
				r.Probe.Name(), err)
			r.enabled = false
			continue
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
	grpcServer := grpc.NewServer(
		// Ping idle clients every 30s; if a ping isn't acked within 10s the
		// connection is dropped, releasing a StreamMetrics handler stuck on a
		// dead-but-not-closed client.
		grpc.KeepaliveParams(keepalive.ServerParameters{
			Time:    30 * time.Second,
			Timeout: 10 * time.Second,
		}),
		// Reject abusive clients that ping too often; allow keepalives with no
		// active stream so an idle subscriber stays connected.
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime:             5 * time.Second,
			PermitWithoutStream: true,
		}),
	)
	pb.RegisterMetricsServer(grpcServer, srv)
	reflection.Register(grpcServer)

	go func() {
		log.Printf("gRPC server listening on %s", grpcAddr)
		// grpc.ErrServerStopped is the normal result of GracefulStop/Stop on
		// shutdown — not a failure worth terminating the process over.
		if err := grpcServer.Serve(lis); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			log.Fatalf("gRPC server error: %v", err)
		}
	}()

	// ── Start perf event reader goroutines ────────────────────────────────
	var shutdown atomic.Bool
	for _, r := range runners {
		if !r.enabled {
			continue
		}
		go func(r *probeRunner) {
			// A panic in a reader goroutine is isolated to that probe — the
			// rest of the daemon keeps running, and the tick simply sees the
			// dimension stop contributing data.
			defer func() {
				if p := recover(); p != nil {
					log.Printf("[%s] reader panic, reader stopped: %v", r.Probe.Name(), p)
				}
			}()
			runReader(r, &shutdown)
		}(r)
	}

	// ── Aggregation ticker ───────────────────────────────────────────────
	ticker := time.NewTicker(aggregationTick)
	defer ticker.Stop()

	// Active anomaly detector. Evaluates each assembled snapshot and
	// broadcasts transition alerts to connected clients without a query.
	detector := alerting.New(nil)

	go func() {
		for range ticker.C {
			// Per-tick panic isolation: a single bad tick (e.g. an aggregate
			// that panics on an unexpected event) is recovered and logged so
			// the following ticks keep running — the daemon never dies on one
			// anomalous window.
			func() {
				defer func() {
					if p := recover(); p != nil {
						log.Printf("[ticker] recovered from panic: %v", p)
					}
				}()

				if shutdown.Load() {
					return
				}

				snap := &pb.MetricsSnapshot{
					TimestampUnixNs: time.Now().UnixNano(),
				}

				for _, r := range runners {
					if !r.enabled {
						continue
					}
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
						// TCP connect data has two paths (successful connects
						// via perf, failure counts via map) but both land on
						// NetData; merge sub-fields like MemData.
						if snap.Net == nil {
							snap.Net = m
						} else {
							snap.Net.Connects = append(snap.Net.Connects, m.Connects...)
							snap.Net.Failures = append(snap.Net.Failures, m.Failures...)
						}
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
					if !r.enabled {
						continue
					}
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
					case *pb.NetData:
						// Failure counts from the conn_fail_counts map.
						if snap.Net == nil {
							snap.Net = m
						} else {
							snap.Net.Connects = append(snap.Net.Connects, m.Connects...)
							snap.Net.Failures = append(snap.Net.Failures, m.Failures...)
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
			}()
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
