package metrics

import (
	"sort"
)

// Bucket thresholds in microseconds.
var bucketThresholds = []struct {
	Name  string
	Limit float64 // microseconds (inclusive upper bound)
}{
	{"0-1ms", 1000},
	{"1-5ms", 5000},
	{"5-20ms", 20000},
	{"20-100ms", 100000},
	{">100ms", -1}, // -1 means unlimited
}

// IOLatencyStats holds computed statistics for a single process.
type IOLatencyStats struct {
	PID           int32
	Comm          string
	TotalIOCount  int64
	P50LatencyUs  float64
	P99LatencyUs  float64
	AvgLatencyUs  float64
	MaxLatencyUs  float64
	LatencyBucket map[string]int64
}

// ComputePercentiles computes P50, P99, avg, max from a sorted slice of latencies (microseconds).
func ComputePercentiles(latencies []float64) (p50, p99, avg, max float64) {
	n := len(latencies)
	if n == 0 {
		return 0, 0, 0, 0
	}

	sorted := make([]float64, n)
	copy(sorted, latencies)
	sort.Float64s(sorted)

	// Average
	var sum float64
	for _, v := range sorted {
		sum += v
	}
	avg = sum / float64(n)

	// P50
	p50 = sorted[n*50/100]
	if n*50/100 >= n {
		p50 = sorted[n-1]
	}

	// P99
	p99 = sorted[n*99/100]
	if n*99/100 >= n {
		p99 = sorted[n-1]
	}

	// Max
	max = sorted[n-1]

	return p50, p99, avg, max
}

// ComputeBuckets returns a map of bucket name → count for the given latencies (microseconds).
func ComputeBuckets(latencies []float64) map[string]int64 {
	buckets := make(map[string]int64)
	for _, b := range bucketThresholds {
		buckets[b.Name] = 0
	}

	for _, lat := range latencies {
		assigned := false
		for _, b := range bucketThresholds {
			if b.Limit < 0 {
				buckets[b.Name]++
				assigned = true
				break
			}
			if lat <= b.Limit {
				// Convert threshold name for bucket: use original bucket name
				buckets[b.Name]++
				assigned = true
				break
			}
		}
		if !assigned {
			buckets[">100ms"]++
		}
	}

	return buckets
}