package alerting_test

import (
	"sync"
	"testing"

	pb "github.com/S1mpleWind/sysgent/daemon/api/gen"
	"github.com/S1mpleWind/sysgent/daemon/pkg/alerting"
)

// ── Helpers ───────────────────────────────────────────────────────────────────

// snapWithIO builds a snapshot whose IO dimension carries one process row per
// given P99 value, each with count samples and a matching max.
func snapWithIO(rows ...struct {
	comm  string
	pid   int32
	count int64
	p99   float64
	max   float64
}) *pb.MetricsSnapshot {
	snap := &pb.MetricsSnapshot{DiskIo: &pb.DiskIOData{}}
	for _, r := range rows {
		snap.DiskIo.Processes = append(snap.DiskIo.Processes, &pb.ProcessIOData{
			Comm: r.comm, Pid: r.pid, TotalIoCount: r.count,
			P99LatencyUs: r.p99, MaxLatencyUs: r.max,
		})
	}
	return snap
}

func ioRow(comm string, pid int32, count int64, p99, max float64) struct {
	comm  string
	pid   int32
	count int64
	p99   float64
	max   float64
} {
	return struct {
		comm  string
		pid   int32
		count int64
		p99   float64
		max   float64
	}{comm, pid, count, p99, max}
}

func countAlerts(alerts []*pb.Alert) int { return len(alerts) }

func findAlert(alerts []*pb.Alert, dim string) *pb.Alert {
	for _, a := range alerts {
		if a.Dimension == dim {
			return a
		}
	}
	return nil
}

// ── Tests ─────────────────────────────────────────────────────────────────────

func TestEvaluate_Transition(t *testing.T) {
	d := alerting.New(nil)
	alerts := d.Evaluate(snapWithIO(
		ioRow("bash", 123, 5, 150000, 200000),
	))
	if countAlerts(alerts) != 1 {
		t.Fatalf("expected 1 alert on normal→anomalous, got %d", countAlerts(alerts))
	}
	a := findAlert(alerts, alerting.DimIO)
	if a == nil {
		t.Fatalf("expected IO alert, got %+v", alerts)
	}
	if a.Recovered {
		t.Fatal("transition alert must not be a recovery")
	}
	if len(a.Processes) != 1 || a.Processes[0].Comm != "bash" {
		t.Fatalf("expected bash in processes, got %+v", a.Processes)
	}
	if a.Processes[0].P99LatencyUs != 150000 {
		t.Fatalf("expected p99 150000, got %v", a.Processes[0].P99LatencyUs)
	}
}

func TestEvaluate_PersistDebounce(t *testing.T) {
	d := alerting.New(nil)
	snap := snapWithIO(ioRow("bash", 123, 5, 150000, 200000))

	alerts1 := d.Evaluate(snap) // transition → alert
	if countAlerts(alerts1) != 1 {
		t.Fatalf("first Evaluate should alert, got %d", countAlerts(alerts1))
	}

	alerts2 := d.Evaluate(snap) // still anomalous → debounced
	if countAlerts(alerts2) != 0 {
		t.Fatalf("persistent anomaly must not re-alert, got %d", countAlerts(alerts2))
	}
}

func TestEvaluate_Recovery(t *testing.T) {
	d := alerting.New(nil)
	bad := snapWithIO(ioRow("bash", 123, 5, 150000, 200000))
	good := &pb.MetricsSnapshot{} // dimension absent (idle)

	if countAlerts(d.Evaluate(bad)) != 1 {
		t.Fatal("expected anomaly alert first")
	}
	alerts := d.Evaluate(good)
	if countAlerts(alerts) != 1 {
		t.Fatalf("expected recovery alert, got %d", countAlerts(alerts))
	}
	a := findAlert(alerts, alerting.DimIO)
	if a == nil || !a.Recovered {
		t.Fatalf("expected recovered IO alert, got %+v", alerts)
	}
	if len(a.Processes) != 0 {
		t.Fatalf("recovery alert must carry no processes, got %+v", a.Processes)
	}
}

func TestEvaluate_MinSamples(t *testing.T) {
	d := alerting.New(nil)
	// P99 above threshold but below MinSamples (3 for IO) → not anomalous.
	alerts := d.Evaluate(snapWithIO(ioRow("bash", 123, 2, 150000, 200000)))
	if countAlerts(alerts) != 0 {
		t.Fatalf("below-min-samples process must not alert, got %d", countAlerts(alerts))
	}
}

func TestEvaluate_TopN(t *testing.T) {
	d := alerting.New(nil)
	snap := snapWithIO(
		ioRow("p1", 1, 5, 50000, 60000),
		ioRow("p2", 2, 5, 300000, 310000),
		ioRow("p3", 3, 5, 250000, 260000),
		ioRow("p4", 4, 5, 200000, 210000),
		ioRow("p5", 5, 5, 150000, 160000),
	)
	alerts := d.Evaluate(snap)
	a := findAlert(alerts, alerting.DimIO)
	if a == nil {
		t.Fatal("expected IO alert")
	}
	if len(a.Processes) != 3 {
		t.Fatalf("expected top-3 offenders, got %d", len(a.Processes))
	}
	// Must be sorted by P99 desc and exclude p1 (below threshold).
	want := []struct {
		comm string
		p99  float64
	}{{"p2", 300000}, {"p3", 250000}, {"p4", 200000}}
	for i, w := range want {
		if a.Processes[i].Comm != w.comm || a.Processes[i].P99LatencyUs != w.p99 {
			t.Fatalf("process %d: want %+v, got comm=%s p99=%v",
				i, w, a.Processes[i].Comm, a.Processes[i].P99LatencyUs)
		}
	}
}

func TestEvaluate_Empty(t *testing.T) {
	d := alerting.New(nil)
	if alerts := d.Evaluate(nil); countAlerts(alerts) != 0 {
		t.Fatalf("nil snapshot must produce no alerts, got %d", countAlerts(alerts))
	}
	if alerts := d.Evaluate(&pb.MetricsSnapshot{}); countAlerts(alerts) != 0 {
		t.Fatalf("empty snapshot must produce no alerts, got %d", countAlerts(alerts))
	}
}

func TestEvaluate_DimensionDisappears(t *testing.T) {
	d := alerting.New(nil)
	bad := snapWithIO(ioRow("bash", 123, 5, 150000, 200000))

	if countAlerts(d.Evaluate(bad)) != 1 {
		t.Fatal("expected anomaly alert first")
	}
	// Dimension vanishes (snap has a net dimension but no io) → recovery.
	alerts := d.Evaluate(&pb.MetricsSnapshot{Net: &pb.NetData{}})
	a := findAlert(alerts, alerting.DimIO)
	if a == nil || !a.Recovered {
		t.Fatalf("expected IO recovery when dimension disappears, got %+v", alerts)
	}
}

func TestEvaluate_ThreadSafety(t *testing.T) {
	d := alerting.New(nil)
	snap := snapWithIO(ioRow("bash", 123, 5, 150000, 200000))

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d.Evaluate(snap)
		}()
	}
	wg.Wait()
	// No data race (run under -race) and no panic.
}
