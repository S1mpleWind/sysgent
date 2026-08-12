package metrics_test

import (
	"math"
	"testing"

	"github.com/S1mpleWind/sysgent/daemon/pkg/metrics"
)

func almostEq(a, b float64) bool {
	diff := math.Abs(a - b)
	return diff < 0.001
}

func TestComputePercentiles_Empty(t *testing.T) {
	p50, p99, avg, max := metrics.ComputePercentiles(nil)
	if p50 != 0 || p99 != 0 || avg != 0 || max != 0 {
		t.Fatalf("expected all zero for empty input, got p50=%f p99=%f avg=%f max=%f", p50, p99, avg, max)
	}
}

func TestComputePercentiles_Single(t *testing.T) {
	vals := []float64{42.0}
	p50, p99, avg, max := metrics.ComputePercentiles(vals)
	if !almostEq(p50, 42.0) || !almostEq(p99, 42.0) || !almostEq(avg, 42.0) || !almostEq(max, 42.0) {
		t.Fatalf("expected all 42.0, got p50=%f p99=%f avg=%f max=%f", p50, p99, avg, max)
	}
}

func TestComputePercentiles_TwoValues(t *testing.T) {
	vals := []float64{10.0, 20.0}
	p50, p99, avg, max := metrics.ComputePercentiles(vals)
	if !almostEq(p50, 20.0) || !almostEq(p99, 20.0) || !almostEq(avg, 15.0) || !almostEq(max, 20.0) {
		t.Fatalf("unexpected: p50=%f p99=%f avg=%f max=%f", p50, p99, avg, max)
	}
}

func TestComputePercentiles_Normal(t *testing.T) {
	vals := make([]float64, 100)
	for i := range vals {
		vals[i] = float64(i)
	}
	p50, p99, avg, max := metrics.ComputePercentiles(vals)
	if !almostEq(p50, 50.0) {
		t.Fatalf("expected P50=50, got %f", p50)
	}
	if !almostEq(p99, 99.0) {
		t.Fatalf("expected P99=99, got %f", p99)
	}
	if !almostEq(avg, 49.5) {
		t.Fatalf("expected avg=49.5, got %f", avg)
	}
	if !almostEq(max, 99.0) {
		t.Fatalf("expected max=99, got %f", max)
	}
}

func TestComputePercentiles_DoesNotMutateInput(t *testing.T) {
	original := []float64{5.0, 1.0, 3.0}
	copyVals := make([]float64, len(original))
	copy(copyVals, original)

	metrics.ComputePercentiles(copyVals)

	if !almostEq(original[0], 5.0) || !almostEq(original[1], 1.0) || !almostEq(original[2], 3.0) {
		t.Fatal("ComputePercentiles mutated the input slice")
	}
}

// ---------- ComputeBuckets ----------

func TestComputeBuckets_Empty(t *testing.T) {
	b := metrics.ComputeBuckets(nil)
	expectedBuckets := 5
	if len(b) != expectedBuckets {
		t.Fatalf("expected %d buckets, got %d", expectedBuckets, len(b))
	}
	for name, count := range b {
		if count != 0 {
			t.Fatalf("bucket %s should be 0, got %d", name, count)
		}
	}
}

func TestComputeBuckets_AllRanges(t *testing.T) {
	vals := []float64{
		500,    // 0-1ms
		2000,   // 1-5ms
		10000,  // 5-20ms
		50000,  // 20-100ms
		200000, // >100ms
	}
	b := metrics.ComputeBuckets(vals)

	if b["0-1ms"] != 1 {
		t.Errorf("0-1ms expected 1, got %d", b["0-1ms"])
	}
	if b["1-5ms"] != 1 {
		t.Errorf("1-5ms expected 1, got %d", b["1-5ms"])
	}
	if b["5-20ms"] != 1 {
		t.Errorf("5-20ms expected 1, got %d", b["5-20ms"])
	}
	if b["20-100ms"] != 1 {
		t.Errorf("20-100ms expected 1, got %d", b["20-100ms"])
	}
	if b[">100ms"] != 1 {
		t.Errorf(">100ms expected 1, got %d", b[">100ms"])
	}
}

func TestComputeBuckets_Boundary(t *testing.T) {
	vals := []float64{
		0,     // 0-1ms
		1000,  // 0-1ms (exact boundary, <= 1000)
		1001,  // 1-5ms
		5000,  // 1-5ms (exact boundary)
		5001,  // 5-20ms
	}
	b := metrics.ComputeBuckets(vals)

	if b["0-1ms"] != 2 {
		t.Errorf("0-1ms expected 2, got %d", b["0-1ms"])
	}
	if b["1-5ms"] != 2 {
		t.Errorf("1-5ms expected 2, got %d", b["1-5ms"])
	}
	if b["5-20ms"] != 1 {
		t.Errorf("5-20ms expected 1, got %d", b["5-20ms"])
	}
}

// ---------- ComputeSchedBuckets ----------

func TestComputeSchedBuckets_Empty(t *testing.T) {
	b := metrics.ComputeSchedBuckets(nil)
	expectedBuckets := 5
	if len(b) != expectedBuckets {
		t.Fatalf("expected %d buckets, got %d", expectedBuckets, len(b))
	}
	for name, count := range b {
		if count != 0 {
			t.Fatalf("bucket %s should be 0, got %d", name, count)
		}
	}
}

func TestComputeSchedBuckets_AllRanges(t *testing.T) {
	vals := []float64{
		25,    // 0-50us
		100,   // 50-200us
		500,   // 200us-1ms
		3000,  // 1-5ms
		8000,  // >5ms
	}
	b := metrics.ComputeSchedBuckets(vals)

	if b["0-50us"] != 1 {
		t.Errorf("0-50us expected 1, got %d", b["0-50us"])
	}
	if b["50-200us"] != 1 {
		t.Errorf("50-200us expected 1, got %d", b["50-200us"])
	}
	if b["200us-1ms"] != 1 {
		t.Errorf("200us-1ms expected 1, got %d", b["200us-1ms"])
	}
	if b["1-5ms"] != 1 {
		t.Errorf("1-5ms expected 1, got %d", b["1-5ms"])
	}
	if b[">5ms"] != 1 {
		t.Errorf(">5ms expected 1, got %d", b[">5ms"])
	}
}

func TestComputeSchedBuckets_Boundary(t *testing.T) {
	vals := []float64{
		0,    // 0-50us
		50,   // 0-50us (exact boundary, <= 50)
		51,   // 50-200us
		200,  // 50-200us (exact boundary)
		201,  // 200us-1ms
	}
	b := metrics.ComputeSchedBuckets(vals)

	if b["0-50us"] != 2 {
		t.Errorf("0-50us expected 2, got %d", b["0-50us"])
	}
	if b["50-200us"] != 2 {
		t.Errorf("50-200us expected 2, got %d", b["50-200us"])
	}
	if b["200us-1ms"] != 1 {
		t.Errorf("200us-1ms expected 1, got %d", b["200us-1ms"])
	}
}

// ---------- ComputeMemBuckets ----------

func TestComputeMemBuckets_Empty(t *testing.T) {
	b := metrics.ComputeMemBuckets(nil)
	expectedBuckets := 5
	if len(b) != expectedBuckets {
		t.Fatalf("expected %d buckets, got %d", expectedBuckets, len(b))
	}
	for name, count := range b {
		if count != 0 {
			t.Fatalf("bucket %s should be 0, got %d", name, count)
		}
	}
}

func TestComputeMemBuckets_AllRanges(t *testing.T) {
	vals := []float64{
		500,     // 0-1ms
		5000,    // 1-10ms
		50000,   // 10-100ms
		500000,  // 100ms-1s
		2000000, // >1s
	}
	b := metrics.ComputeMemBuckets(vals)

	if b["0-1ms"] != 1 {
		t.Errorf("0-1ms expected 1, got %d", b["0-1ms"])
	}
	if b["1-10ms"] != 1 {
		t.Errorf("1-10ms expected 1, got %d", b["1-10ms"])
	}
	if b["10-100ms"] != 1 {
		t.Errorf("10-100ms expected 1, got %d", b["10-100ms"])
	}
	if b["100ms-1s"] != 1 {
		t.Errorf("100ms-1s expected 1, got %d", b["100ms-1s"])
	}
	if b[">1s"] != 1 {
		t.Errorf(">1s expected 1, got %d", b[">1s"])
	}
}

func TestComputeMemBuckets_Boundary(t *testing.T) {
	vals := []float64{
		0,      // 0-1ms
		1000,   // 0-1ms (exact boundary, <= 1000)
		1001,   // 1-10ms
		10000,  // 1-10ms (exact boundary)
		10001,  // 10-100ms
	}
	b := metrics.ComputeMemBuckets(vals)

	if b["0-1ms"] != 2 {
		t.Errorf("0-1ms expected 2, got %d", b["0-1ms"])
	}
	if b["1-10ms"] != 2 {
		t.Errorf("1-10ms expected 2, got %d", b["1-10ms"])
	}
	if b["10-100ms"] != 1 {
		t.Errorf("10-100ms expected 1, got %d", b["10-100ms"])
	}
}

// ---------- ComputeNetBuckets ----------

func TestComputeNetBuckets_Empty(t *testing.T) {
	b := metrics.ComputeNetBuckets(nil)
	expectedBuckets := 5
	if len(b) != expectedBuckets {
		t.Fatalf("expected %d buckets, got %d", expectedBuckets, len(b))
	}
	for name, count := range b {
		if count != 0 {
			t.Fatalf("bucket %s should be 0, got %d", name, count)
		}
	}
}

func TestComputeNetBuckets_AllRanges(t *testing.T) {
	vals := []float64{
		500,    // 0-1ms
		2000,   // 1-5ms
		10000,  // 5-20ms
		50000,  // 20-100ms
		200000, // >100ms
	}
	b := metrics.ComputeNetBuckets(vals)

	if b["0-1ms"] != 1 {
		t.Errorf("0-1ms expected 1, got %d", b["0-1ms"])
	}
	if b["1-5ms"] != 1 {
		t.Errorf("1-5ms expected 1, got %d", b["1-5ms"])
	}
	if b["5-20ms"] != 1 {
		t.Errorf("5-20ms expected 1, got %d", b["5-20ms"])
	}
	if b["20-100ms"] != 1 {
		t.Errorf("20-100ms expected 1, got %d", b["20-100ms"])
	}
	if b[">100ms"] != 1 {
		t.Errorf(">100ms expected 1, got %d", b[">100ms"])
	}
}

func TestComputeNetBuckets_Boundary(t *testing.T) {
	vals := []float64{
		0,     // 0-1ms
		1000,  // 0-1ms (exact boundary, <= 1000)
		1001,  // 1-5ms
		5000,  // 1-5ms (exact boundary)
		5001,  // 5-20ms
	}
	b := metrics.ComputeNetBuckets(vals)

	if b["0-1ms"] != 2 {
		t.Errorf("0-1ms expected 2, got %d", b["0-1ms"])
	}
	if b["1-5ms"] != 2 {
		t.Errorf("1-5ms expected 2, got %d", b["1-5ms"])
	}
	if b["5-20ms"] != 1 {
		t.Errorf("5-20ms expected 1, got %d", b["5-20ms"])
	}
}
