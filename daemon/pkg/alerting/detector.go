// Package alerting implements active anomaly detection for the SysGent daemon.
//
// Each aggregation tick, the daemon runs a Detector over the freshly assembled
// MetricsSnapshot. A dimension is "anomalous" when at least one process has
// P99 latency above the dimension's threshold (with enough samples). Alerts are
// emitted only at the two state transitions — normal→anomalous (anomaly alert)
// and anomalous→normal (recovery alert); a dimension that stays anomalous keeps
// its state and is not re-reported, which debounces the alert stream.
package alerting

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	pb "github.com/S1mpleWind/sysgent/daemon/api/gen"
)

// Dimension names, used as Alert.dimension values and map keys.
const (
	DimIO  = "io"
	DimCPU = "cpu"
	DimMem = "mem"
	DimNet = "net"
)

// Config is the alert threshold for a single dimension.
type Config struct {
	ThresholdUs float64 // P99 above this (µs) marks the process anomalous
	MinSamples  int64   // a process needs at least this many samples to count

	// CriticalThresholdUs grades an anomaly alert "critical" when the worst
	// offender's P99 exceeds it; 0 disables critical grading for the dimension
	// (alerts stay "warning"). Recovery alerts are always "warning".
	CriticalThresholdUs float64
}

// DefaultConfig returns the threshold set aligned with the diagnostic
// methodology in the agent's system prompt. Each warning threshold is the
// lower bound of the dimension's largest latency bucket (i.e. P99 in the
// catch-all bucket is an anomaly):
//
//	io:  >100ms — deep-queue / hardware-bound I/O
//	cpu: >5ms   — sched catch-all bucket; P99 over 5ms is heavy contention
//	mem: >100ms — "direct reclaim >100ms → deep reclaim / writeback".
//	             Deliberately NOT the mem bucket catch-all (>1s): reclaim at
//	             >100ms already signals memory pressure worth surfacing.
//	             Do not "fix" this to 1000000.
//	net: >100ms — "P99 in >100ms bucket → RTT / packet loss".
//
// Critical thresholds mark a P99 that is no longer a spike but a deep hang:
// io/net/mem >1s (mem exactly the bucket catch-all the prompt calls "严重"),
// cpu >50ms (a thread waiting 50ms to be scheduled is being starved).
//
// MinSamples guards against transient single-tick spikes: io/cpu/mem need 3
// samples, net needs 1 (connects are sparse — one slow connect is meaningful).
func DefaultConfig() map[string]Config {
	return map[string]Config{
		DimIO:  {ThresholdUs: 100000, MinSamples: 3, CriticalThresholdUs: 1000000},
		DimCPU: {ThresholdUs: 5000, MinSamples: 3, CriticalThresholdUs: 50000},
		DimMem: {ThresholdUs: 100000, MinSamples: 3, CriticalThresholdUs: 1000000},
		DimNet: {ThresholdUs: 100000, MinSamples: 1, CriticalThresholdUs: 1000000},
	}
}

// topN is how many offending processes an anomaly alert carries.
const topN = 3

// Detector tracks per-dimension anomaly state and emits transition alerts.
// A single instance is shared by the ticker goroutine; Evaluate is mutex-guarded
// and safe for concurrent use.
type Detector struct {
	cfg   map[string]Config
	mu    sync.Mutex
	state map[string]bool // dimension → currently anomalous?
}

// New returns a Detector with the given per-dimension config (nil → defaults).
func New(cfg map[string]Config) *Detector {
	if cfg == nil {
		cfg = DefaultConfig()
	}
	return &Detector{cfg: cfg, state: make(map[string]bool)}
}

// procMetric is a dimension-agnostic per-process row, normalized from the
// four per-process proto messages.
type procMetric struct {
	Pid   int32
	Comm  string
	Count int64
	P99Us float64
	MaxUs float64
}

// Evaluate inspects one snapshot and returns the alerts to broadcast for this
// tick (0..len(dimensions) of them). It only reports state transitions, so a
// dimension that stays anomalous across ticks produces exactly one alert.
func (d *Detector) Evaluate(snap *pb.MetricsSnapshot) []*pb.Alert {
	d.mu.Lock()
	defer d.mu.Unlock()

	var alerts []*pb.Alert
	for _, dim := range []string{DimIO, DimCPU, DimMem, DimNet} {
		procs := collectProcesses(dim, snap) // already sorted by P99 desc
		cfg := d.cfg[dim]

		// Offenders: P99 above the threshold with enough samples.
		offenders := procs[:0]
		for _, p := range procs {
			if p.P99Us > cfg.ThresholdUs && p.Count >= cfg.MinSamples {
				offenders = append(offenders, p)
			}
		}

		anomalous := len(offenders) > 0
		switch {
		case anomalous && !d.state[dim]:
			d.state[dim] = true
			alerts = append(alerts, buildAlert(dim, cfg, offenders, false))
		case !anomalous && d.state[dim]:
			d.state[dim] = false
			alerts = append(alerts, buildAlert(dim, cfg, nil, true))
		}
		// Persistent anomalous / persistent normal → no alert (debounce).
	}
	return alerts
}

// collectProcesses normalizes one dimension's per-process rows into
// []procMetric, sorted by P99 descending. An absent/empty dimension message
// (idle tick) returns nil, which drives the recovery transition.
func collectProcesses(dim string, snap *pb.MetricsSnapshot) []procMetric {
	var out []procMetric
	switch dim {
	case DimIO:
		if snap == nil || snap.DiskIo == nil {
			return nil
		}
		for _, p := range snap.DiskIo.Processes {
			out = append(out, procMetric{p.Pid, p.Comm, p.TotalIoCount, p.P99LatencyUs, p.MaxLatencyUs})
		}
	case DimCPU:
		if snap == nil || snap.Cpu == nil {
			return nil
		}
		for _, p := range snap.Cpu.Processes {
			out = append(out, procMetric{p.Pid, p.Comm, p.TotalWakeups, p.P99LatencyUs, p.MaxLatencyUs})
		}
	case DimMem:
		if snap == nil || snap.Mem == nil {
			return nil
		}
		// Allocs are count-only (no P99) and never participate in alerting.
		for _, p := range snap.Mem.Reclaim {
			out = append(out, procMetric{p.Pid, p.Comm, p.TotalReclaims, p.P99LatencyUs, p.MaxLatencyUs})
		}
	case DimNet:
		if snap == nil || snap.Net == nil {
			return nil
		}
		for _, p := range snap.Net.Connects {
			out = append(out, procMetric{p.Pid, p.Comm, p.TotalConnects, p.P99LatencyUs, p.MaxLatencyUs})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].P99Us > out[j].P99Us })
	return out
}

// buildAlert assembles an anomaly (recovered=false) or recovery (recovered=true)
// alert. Anomaly alerts carry the top-3 offenders with per-process detail.
// Grading: the alert is "critical" when the worst offender (offenders[0], P99
// desc) clears the dimension's CriticalThresholdUs; otherwise "warning". The
// grade is decided by the worst process because a single deep hang is what
// should escalate, even if the rest are merely slow.
func buildAlert(dim string, cfg Config, offenders []procMetric, recovered bool) *pb.Alert {
	a := &pb.Alert{
		TimestampUnixNs: time.Now().UnixNano(),
		Dimension:       dim,
		Severity:        "warning",
		Recovered:       recovered,
	}
	if recovered {
		a.Message = fmt.Sprintf("%s 维度已恢复正常，未再检出 P99 超过 %.0fµs 的进程。",
			dimName(dim), cfg.ThresholdUs)
		return a
	}

	if cfg.CriticalThresholdUs > 0 && offenders[0].P99Us > cfg.CriticalThresholdUs {
		a.Severity = "critical"
	}

	n := len(offenders)
	if n > topN {
		n = topN
	}
	var parts []string
	for _, p := range offenders[:n] {
		parts = append(parts, fmt.Sprintf("%s(PID %d, P99=%.0fµs, 样本=%d)",
			p.Comm, p.Pid, p.P99Us, p.Count))
		a.Processes = append(a.Processes, &pb.AlertProcess{
			Pid:          p.Pid,
			Comm:         p.Comm,
			Count:        p.Count,
			P99LatencyUs: p.P99Us,
			MaxLatencyUs: p.MaxUs,
		})
	}
	prefix := ""
	if a.Severity == "critical" {
		prefix = "⚠️ 严重："
	}
	a.Message = fmt.Sprintf("%s%s 维度异常：%d 个进程 P99 延迟超过 %.0fµs。Top: %s",
		prefix, dimName(dim), len(offenders), cfg.ThresholdUs, strings.Join(parts, ", "))
	return a
}

func dimName(dim string) string {
	switch dim {
	case DimIO:
		return "IO"
	case DimCPU:
		return "CPU 调度"
	case DimMem:
		return "内存"
	case DimNet:
		return "网络"
	}
	return dim
}
