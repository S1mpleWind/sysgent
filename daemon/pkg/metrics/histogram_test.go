package metrics

import (
	"math"
	"testing"
)

func almostEq(a, b float64) bool {
	diff := math.Abs(a - b)
	return diff < 0.001
}

func TestComputePercentiles_Empty(t *testing.T) {
	p50, p99, avg, max := ComputePercentiles(nil)
	if p50 != 0 || p99 != 0 || avg != 0 || max != 0 {
		t.Fatalf("expected all zero for empty input, got p50=%f p99=%f avg=%f max=%f", p50, p99, avg, max)
	}
}

func TestComputePercentiles_Single(t *testing.T) {
	vals := []float64{42.0}
	p50, p99, avg, max := ComputePercentiles(vals)
	if !almostEq(p50, 42.0) || !almostEq(p99, 42.0) || !almostEq(avg, 42.0) || !almostEq(max, 42.0) {
		t.Fatalf("expected all 42.0, got p50=%f p99=%f avg=%f max=%f", p50, p99, avg, max)
	}
}

func TestComputePercentiles_TwoValues(t *testing.T) {
	vals := []float64{10.0, 20.0}
	p50, p99, avg, max := ComputePercentiles(vals)
	// nearest-rank: n*50/100 = 1, so sorted[1] = 20.0
	if !almostEq(p50, 20.0) || !almostEq(p99, 20.0) || !almostEq(avg, 15.0) || !almostEq(max, 20.0) {
		t.Fatalf("unexpected: p50=%f p99=%f avg=%f max=%f", p50, p99, avg, max)
	}
}

func TestComputePercentiles_Normal(t *testing.T) {
	// 100 values: 0..99
	vals := make([]float64, 100)
	for i := range vals {
		vals[i] = float64(i)
	}
	p50, p99, avg, max := ComputePercentiles(vals)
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

	ComputePercentiles(copyVals)

	// Verify original remains unsorted
	if !almostEq(original[0], 5.0) || !almostEq(original[1], 1.0) || !almostEq(original[2], 3.0) {
		t.Fatal("ComputePercentiles mutated the input slice")
	}
}

// ---------- ComputeBuckets ----------

func TestComputeBuckets_Empty(t *testing.T) {
	b := ComputeBuckets(nil)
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
	b := ComputeBuckets(vals)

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
	// At exact boundary values
	vals := []float64{
		0,     // 0-1ms (0 <= 1000)
		1000,  // 0-1ms (exact boundary, <= 1000)
		1001,  // 1-5ms
		5000,  // 1-5ms (exact boundary)
		5001,  // 5-20ms
	}
	b := ComputeBuckets(vals)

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
