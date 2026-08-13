package main

import (
	"context"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	pb "github.com/S1mpleWind/sysgent/daemon/api/gen"
)

// ── Subscriber registry unit tests ────────────────────────────────────────────

func TestRegisterUnregister_ClosesChannel(t *testing.T) {
	s := &metricsServer{}
	id, ch := s.register()

	s.subsMu.Lock()
	_, ok := s.subs[id]
	s.subsMu.Unlock()
	if !ok {
		t.Fatal("subscriber not registered")
	}

	s.unregister(id)
	s.subsMu.Lock()
	_, ok = s.subs[id]
	s.subsMu.Unlock()
	if ok {
		t.Fatal("subscriber still registered after unregister")
	}

	// The channel must be closed so a later send would panic — guarded by
	// Broadcast holding subsMu, so a removed channel is never sent to.
	select {
	case _, open := <-ch:
		if open {
			t.Fatal("channel not closed after unregister")
		}
	default:
		t.Fatal("channel not closed after unregister (would block)")
	}
}

func TestUnregister_Idempotent(t *testing.T) {
	s := &metricsServer{}
	id, _ := s.register()
	s.unregister(id)
	s.unregister(id) // must not panic
}

func TestBroadcast_DeliversToFastConsumer(t *testing.T) {
	s := &metricsServer{}
	s.register()
	_, ch := s.register()

	s.Broadcast(&pb.Alert{Dimension: "io"})
	select {
	case a := <-ch:
		if a.Dimension != "io" {
			t.Fatalf("got alert for dimension %q, want io", a.Dimension)
		}
	case <-time.After(time.Second):
		t.Fatal("fast consumer did not receive broadcast")
	}
}

func TestBroadcast_SlowConsumerDropsNonBlocking(t *testing.T) {
	s := &metricsServer{}
	_, ch := s.register()

	// 100 broadcasts into a 16-slot buffer: the send must never block (slow
	// consumers drop alerts) and exactly the first 16 must be queued.
	done := make(chan struct{})
	go func() {
		for i := 0; i < 100; i++ {
			s.Broadcast(&pb.Alert{Dimension: "net"})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Broadcast blocked on full buffer — should drop instead")
	}
	if n := len(ch); n != 16 {
		t.Fatalf("slow consumer should hold exactly 16 alerts, got %d", n)
	}
}

func TestBroadcast_AfterUnregister_NoPanic(t *testing.T) {
	s := &metricsServer{}
	id, _ := s.register()
	s.unregister(id)

	// Must be a no-op, not a panic or send-on-closed (checked under -race).
	s.Broadcast(&pb.Alert{Dimension: "mem"})
}

func TestBroadcast_MultipleSubscribers(t *testing.T) {
	s := &metricsServer{}
	_, ch1 := s.register()
	_, ch2 := s.register()

	s.Broadcast(&pb.Alert{Dimension: "cpu"})
	for name, ch := range map[string]chan *pb.Alert{"ch1": ch1, "ch2": ch2} {
		select {
		case <-ch:
		case <-time.After(time.Second):
			t.Fatalf("subscriber %s missed the broadcast", name)
		}
	}
}

// ── gRPC stream integration (in-memory bufconn, no eBPF, no root) ─────────────

// newBufconnServer returns a metricsServer registered on an in-memory gRPC
// server, ready to serve StreamMetrics without touching the network stack.
func newBufconnServer(t *testing.T) (*metricsServer, *bufconn.Listener) {
	t.Helper()
	lis := bufconn.Listen(1024 * 1024)
	srv := &metricsServer{}
	gs := grpc.NewServer()
	pb.RegisterMetricsServer(gs, srv)
	go func() {
		// Serve returns grpc.ErrServerStopped on Stop (Cleanup); ignore it.
		_ = gs.Serve(lis)
	}()
	t.Cleanup(gs.Stop)
	return srv, lis
}

func dialBufconn(t *testing.T, lis *bufconn.Listener) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient(
		"passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("dial bufconn: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

// recvMsg blocks for the next stream message, failing the test if none arrives
// within timeout.
func recvMsg(t *testing.T, stream pb.Metrics_StreamMetricsClient, timeout time.Duration) (*pb.ServerMessage, error) {
	t.Helper()
	type result struct {
		msg *pb.ServerMessage
		err error
	}
	ch := make(chan result, 1)
	go func() {
		msg, err := stream.Recv()
		ch <- result{msg, err}
	}()
	select {
	case r := <-ch:
		return r.msg, r.err
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for stream message")
		return nil, nil
	}
}

// recvUntil recvs messages until pred matches one, or the overall timeout
// expires. Snapshot ticks and broadcast alerts arrive on the same stream with
// no guaranteed order, so tests match on content instead of position.
func recvUntil(t *testing.T, stream pb.Metrics_StreamMetricsClient,
	timeout time.Duration, pred func(*pb.ServerMessage) bool) *pb.ServerMessage {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		msg, err := recvMsg(t, stream, time.Until(deadline))
		if err != nil {
			t.Fatalf("recv error while waiting for message: %v", err)
		}
		if pred(msg) {
			return msg
		}
	}
	t.Fatal("no matching message before timeout")
	return nil
}

func asSnapshot(msg *pb.ServerMessage) *pb.MetricsSnapshot {
	if s, ok := msg.Payload.(*pb.ServerMessage_Snapshot); ok {
		return s.Snapshot
	}
	return nil
}

func asAlert(msg *pb.ServerMessage) *pb.Alert {
	if a, ok := msg.Payload.(*pb.ServerMessage_Alert); ok {
		return a.Alert
	}
	return nil
}

// waitFor polls cond until it returns true or the timeout expires.
func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not satisfied before timeout")
}

func TestStreamMetrics_FirstFrameIsSnapshotHeartbeat(t *testing.T) {
	_, lis := newBufconnServer(t)
	conn := dialBufconn(t, lis)
	client := pb.NewMetricsClient(conn)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream, err := client.StreamMetrics(ctx, &pb.StreamRequest{IntervalMs: 50})
	if err != nil {
		t.Fatalf("StreamMetrics: %v", err)
	}

	// The first frame is sent on connect, before any SetSnapshot — it must
	// still be a ServerMessage_Snapshot wrapper so the client's "no data yet"
	// HasField('snapshot') contract holds.
	msg, err := recvMsg(t, stream, 2*time.Second)
	if err != nil {
		t.Fatalf("recv heartbeat: %v", err)
	}
	if asSnapshot(msg) == nil {
		t.Fatalf("first frame must be a snapshot heartbeat, got %T", msg.Payload)
	}
}

func TestStreamMetrics_SetSnapshotDeliveredNextTick(t *testing.T) {
	srv, lis := newBufconnServer(t)
	conn := dialBufconn(t, lis)
	client := pb.NewMetricsClient(conn)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream, err := client.StreamMetrics(ctx, &pb.StreamRequest{IntervalMs: 50})
	if err != nil {
		t.Fatalf("StreamMetrics: %v", err)
	}
	recvMsg(t, stream, 2*time.Second) // consume the heartbeat

	snap := &pb.MetricsSnapshot{TimestampUnixNs: 987654321}
	srv.SetSnapshot(snap)

	got := recvUntil(t, stream, 3*time.Second, func(m *pb.ServerMessage) bool {
		s := asSnapshot(m)
		return s != nil && s.TimestampUnixNs == 987654321
	})
	if got == nil {
		t.Fatal("SetSnapshot content not delivered on the stream")
	}
}

func TestStreamMetrics_BroadcastAlertDelivered(t *testing.T) {
	srv, lis := newBufconnServer(t)
	conn := dialBufconn(t, lis)
	client := pb.NewMetricsClient(conn)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream, err := client.StreamMetrics(ctx, &pb.StreamRequest{IntervalMs: 50})
	if err != nil {
		t.Fatalf("StreamMetrics: %v", err)
	}
	recvMsg(t, stream, 2*time.Second) // consume the heartbeat

	alert := &pb.Alert{Dimension: "net", Severity: "critical", Message: "boom"}
	srv.Broadcast(alert)

	got := recvUntil(t, stream, 3*time.Second, func(m *pb.ServerMessage) bool {
		a := asAlert(m)
		return a != nil && a.Message == "boom" && a.Severity == "critical"
	})
	if got == nil {
		t.Fatal("broadcast alert not delivered on the stream")
	}
}

func TestStreamMetrics_CancelUnregistersSubscriber(t *testing.T) {
	srv, lis := newBufconnServer(t)
	conn := dialBufconn(t, lis)
	client := pb.NewMetricsClient(conn)

	ctx, cancel := context.WithCancel(context.Background())
	stream, err := client.StreamMetrics(ctx, &pb.StreamRequest{IntervalMs: 50})
	if err != nil {
		t.Fatalf("StreamMetrics: %v", err)
	}
	recvMsg(t, stream, 2*time.Second) // heartbeat → handler has registered

	cancel()

	// The client observes the cancellation as a stream error.
	if _, err := recvMsg(t, stream, 2*time.Second); err == nil {
		t.Fatal("expected an error after cancel, got a message")
	}

	// The handler's deferred unregister must remove the subscriber.
	waitFor(t, 2*time.Second, func() bool {
		srv.subsMu.Lock()
		defer srv.subsMu.Unlock()
		return len(srv.subs) == 0
	})
}
