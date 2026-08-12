package metrics

import (
	"sort"
)

// bucketThreshold defines one latency histogram bucket.
type bucketThreshold struct {
	Name  string
	Limit float64 // microseconds (inclusive upper bound); -1 means unlimited (catch-all)
}

// ioBucketThresholds are the block-I/O latency buckets in microseconds.
var ioBucketThresholds = []bucketThreshold{
	{"0-1ms", 1000},
	{"1-5ms", 5000},
	{"5-20ms", 20000},
	{"20-100ms", 100000},
	{">100ms", -1}, // -1 means unlimited
}

// schedBucketThresholds are the scheduling wakeup-latency buckets in
// microseconds. Run-queue delays are typically far smaller than I/O, so the
// first two buckets go below 1ms to expose CPU contention (0-50us healthy,
// >200us under load).
var schedBucketThresholds = []bucketThreshold{
	{"0-50us", 50},
	{"50-200us", 200},
	{"200us-1ms", 1000},
	{"1-5ms", 5000},
	{">5ms", -1}, // -1 means unlimited
}

// memBucketThresholds are the direct-reclaim latency buckets in microseconds.
// Reclaim happens at ms scale: a healthy system rarely reclaims at all, so
// any samples landing in the >100ms bucket signal deep reclaim / writeback.
var memBucketThresholds = []bucketThreshold{
	{"0-1ms", 1000},
	{"1-10ms", 10000},
	{"10-100ms", 100000},
	{"100ms-1s", 1000000},
	{">1s", -1}, // -1 means unlimited
}

// netBucketThresholds are the TCP connect-latency buckets in microseconds.
// Connect latency is handshake/RTT scale (ms), so the thresholds mirror the
// I/O set: everything < 1ms (loopback / LAN) is healthy, > 100ms signals
// network RTT / packet loss.
var netBucketThresholds = []bucketThreshold{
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

// computeBuckets bins latencies (microseconds) into the given threshold
// buckets. Thresholds are evaluated in order and the catch-all bucket
// (Limit < 0) always matches, so every latency is assigned exactly once.
func computeBuckets(latencies []float64, thresholds []bucketThreshold) map[string]int64 {
	buckets := make(map[string]int64)
	for _, b := range thresholds {
		buckets[b.Name] = 0
	}

	for _, lat := range latencies {
		for _, b := range thresholds {
			if b.Limit < 0 || lat <= b.Limit {
				buckets[b.Name]++
				break
			}
		}
	}

	return buckets
}

// ComputeBuckets returns the block-I/O latency bucket histogram for the given
// latencies (microseconds).
func ComputeBuckets(latencies []float64) map[string]int64 {
	return computeBuckets(latencies, ioBucketThresholds)
}

// ComputeSchedBuckets returns the scheduling wakeup-latency bucket histogram
// for the given latencies (microseconds).
func ComputeSchedBuckets(latencies []float64) map[string]int64 {
	return computeBuckets(latencies, schedBucketThresholds)
}

// ComputeMemBuckets returns the direct-reclaim latency bucket histogram for
// the given latencies (microseconds).
func ComputeMemBuckets(latencies []float64) map[string]int64 {
	return computeBuckets(latencies, memBucketThresholds)
}

// ComputeNetBuckets returns the TCP connect-latency bucket histogram for the
// given latencies (microseconds).
func ComputeNetBuckets(latencies []float64) map[string]int64 {
	return computeBuckets(latencies, netBucketThresholds)
}
