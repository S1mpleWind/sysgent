package main

import (
	"encoding/binary"
	"log"
	"net"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/cilium/ebpf/perf"
	"google.golang.org/grpc"
	"google.golang.org/grpc/reflection"

	pb "github.com/S1mpleWind/sysgent/daemon/api/gen"
	"github.com/S1mpleWind/sysgent/daemon/pkg/loader"
	"github.com/S1mpleWind/sysgent/daemon/pkg/metrics"
)

// ioEvent matches the packed C struct io_event_t in ebpf/headers/common.h.
// Raw-buffer layout (36 bytes): PID(4) + Sector(8) + LatencyNs(8) + Comm(16).
type ioEvent struct {
	PID       uint32
	Sector    uint64
	LatencyNs uint64
	Comm      [16]byte
}

const (
	defaultGRPCPort    = ":50051"
	defaultEBPFObjPath = "ebpf/probes/block_io.o"
	aggregateInterval  = 1 * time.Second
)

type metricsServer struct {
	pb.UnimplementedMetricsServer
	mu           sync.RWMutex
	latestStats  []*metrics.IOLatencyStats
	timestampNs  int64
}

func (s *metricsServer) StreamMetrics(req *pb.StreamRequest, stream pb.Metrics_StreamMetricsServer) error {
	log.Printf("gRPC client connected, interval=%dms", req.IntervalMs)

	for {
		select {
		case <-stream.Context().Done():
			log.Println("gRPC client disconnected")
			return nil
		default:
			s.mu.RLock()
			stats := s.latestStats
			ts := s.timestampNs
			s.mu.RUnlock()

			if stats == nil || len(stats) == 0 {
				// Send empty snapshot
				_ = stream.Send(&pb.MetricsSnapshot{
					TimestampUnixNs: time.Now().UnixNano(),
				})
			} else {
				snapshot := &pb.MetricsSnapshot{
					TimestampUnixNs: ts,
				}
				for _, stat := range stats {
					pbProc := &pb.ProcessIOData{
						Pid:           stat.PID,
						Comm:          stat.Comm,
						TotalIoCount:  stat.TotalIOCount,
						P50LatencyUs:  stat.P50LatencyUs,
						P99LatencyUs:  stat.P99LatencyUs,
						AvgLatencyUs:  stat.AvgLatencyUs,
						MaxLatencyUs:  stat.MaxLatencyUs,
						LatencyBuckets: stat.LatencyBucket,
					}
					snapshot.Processes = append(snapshot.Processes, pbProc)
				}
				if err := stream.Send(snapshot); err != nil {
					log.Printf("gRPC send error: %v", err)
					return err
				}
			}

			// Wait for the requested interval before sending the next snapshot
			interval := time.Duration(req.IntervalMs) * time.Millisecond
			if interval <= 0 {
				interval = aggregateInterval
			}
			time.Sleep(interval)
		}
	}
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lshortfile)
	log.Printf("Hello from Daemon, PID: %d", os.Getpid())

	// Parse arguments
	grpcPort := defaultGRPCPort
	ebpfObjPath := defaultEBPFObjPath
	if len(os.Args) > 1 {
		grpcPort = ":" + os.Args[1]
	}
	if len(os.Args) > 2 {
		ebpfObjPath = os.Args[2]
	}

	// ── Load eBPF ──────────────────────────────────────────────────────
	log.Printf("Loading eBPF program from %s ...", ebpfObjPath)
	result, err := loader.Load(ebpfObjPath)
	if err != nil {
		log.Fatalf("Failed to load eBPF: %v", err)
	}
	defer loader.Unload(result)
	log.Println("eBPF loaded successfully")

	// ── Open perf reader ───────────────────────────────────────────────
	reader, err := perf.NewReader(result.Events, 4096*os.Getpagesize())
	if err != nil {
		log.Fatalf("Failed to create perf reader: %v", err)
	}
	defer reader.Close()

	// ── Aggregation state ──────────────────────────────────────────────
	var (
		// mu guards rawEvents and procBuckets
		mu           sync.Mutex
		rawEvents    []ioEvent
		shutdown     atomic.Bool
	)

	// ── Start gRPC server ──────────────────────────────────────────────
	lis, err := net.Listen("tcp", grpcPort)
	if err != nil {
		log.Fatalf("Failed to listen on %s: %v", grpcPort, err)
	}

	srv := &metricsServer{}
	grpcServer := grpc.NewServer()
	pb.RegisterMetricsServer(grpcServer, srv)
	reflection.Register(grpcServer)

	go func() {
		log.Printf("gRPC server listening on %s", grpcPort)
		if err := grpcServer.Serve(lis); err != nil {
			log.Fatalf("gRPC server error: %v", err)
		}
	}()

	// ── Start perf event reader goroutine ──────────────────────────────
	go func() {
		for !shutdown.Load() {
			record, err := reader.Read()
			if err != nil {
				if shutdown.Load() {
					return
				}
				log.Printf("Perf read error: %v", err)
				continue
			}

			if record.LostSamples > 0 {
				log.Printf("Lost %d perf samples", record.LostSamples)
				continue
			}

			if len(record.RawSample) < 36 {
				continue
			}

			var event ioEvent
			event.PID = binary.LittleEndian.Uint32(record.RawSample[0:4])
			event.Sector = binary.LittleEndian.Uint64(record.RawSample[4:12])
			event.LatencyNs = binary.LittleEndian.Uint64(record.RawSample[12:20])
			copy(event.Comm[:], record.RawSample[20:36])

			mu.Lock()
			rawEvents = append(rawEvents, event)
			mu.Unlock()
		}
	}()

	// ── Start aggregation ticker ───────────────────────────────────────
	ticker := time.NewTicker(aggregateInterval)
	defer ticker.Stop()

	go func() {
		for range ticker.C {
			if shutdown.Load() {
				return
			}

			// Swap out the raw events slice
			mu.Lock()
			events := rawEvents
			rawEvents = nil
			mu.Unlock()

			if len(events) == 0 {
				srv.mu.Lock()
				srv.latestStats = nil
				srv.timestampNs = time.Now().UnixNano()
				srv.mu.Unlock()
				continue
			}

			// Group by PID
			type procEvents struct {
				comm     string
				latencyUs []float64
			}
			procMap := make(map[uint32]*procEvents)

			for _, e := range events {
				latUs := float64(e.LatencyNs) / 1000.0 // ns → μs
				comm := string(e.Comm[:])
				// Null-terminated string handling
				for i, c := range comm {
					if c == 0 {
						comm = comm[:i]
						break
					}
				}

				if _, ok := procMap[e.PID]; !ok {
					procMap[e.PID] = &procEvents{comm: comm}
				}
				procMap[e.PID].latencyUs = append(procMap[e.PID].latencyUs, latUs)
			}

			// Compute stats per process
			var allStats []*metrics.IOLatencyStats
			for pid, pe := range procMap {
				p50, p99, avg, max := metrics.ComputePercentiles(pe.latencyUs)
				buckets := metrics.ComputeBuckets(pe.latencyUs)

				allStats = append(allStats, &metrics.IOLatencyStats{
					PID:           int32(pid),
					Comm:          pe.comm,
					TotalIOCount:  int64(len(pe.latencyUs)),
					P50LatencyUs:  p50,
					P99LatencyUs:  p99,
					AvgLatencyUs:  avg,
					MaxLatencyUs:  max,
					LatencyBucket: buckets,
				})
			}

			// Update the server's stats (protected by RWMutex)
			srv.mu.Lock()
			srv.latestStats = allStats
			srv.timestampNs = time.Now().UnixNano()
			srv.mu.Unlock()
		}
	}()

	// ── Wait for shutdown signal ───────────────────────────────────────
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig

	log.Println("Shutting down gracefully...")
	shutdown.Store(true)
	grpcServer.GracefulStop()
	reader.Close()
	loader.Unload(result)
	log.Println("Daemon stopped")
}