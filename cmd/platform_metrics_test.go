package cmd

import (
	"math"
	"testing"
)

func TestHistogramQuantile(t *testing.T) {
	// 100 requests: 50 up to 10ms, 40 more up to 100ms, 9 more up to 1s, 1 over.
	buckets := sortedBuckets(map[string]float64{
		"0.01": 50, "0.1": 90, "1": 99, "+Inf": 100,
	})
	tests := []struct {
		q    float64
		want float64
	}{
		{0.25, 0.005}, // halfway into the first bucket, which starts at 0
		{0.5, 0.01},   // exactly the first bucket's bound
		{0.7, 0.055},  // 20 of the 40 requests in (0.01, 0.1]
		{0.95, 0.6},   // 5 of the 9 requests in (0.1, 1]
		{0.995, 1},    // in the +Inf bucket: the highest finite bound
	}
	for _, tt := range tests {
		if got := histogramQuantile(tt.q, buckets); math.Abs(got-tt.want) > 1e-12 {
			t.Errorf("histogramQuantile(%v) = %v, want %v", tt.q, got, tt.want)
		}
	}
}

func TestSortedBucketsOrdersAndMakesMonotonic(t *testing.T) {
	// Bounds sort numerically, not as strings, and a dip is lifted.
	got := sortedBuckets(map[string]float64{"10": 5, "2": 6, "+Inf": 7, "0.5": 1})
	want := []histBucket{{"0.5", 1}, {"2", 6}, {"10", 6}, {"+Inf", 7}}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("bucket %d = %v, want %v", i, got[i], want[i])
		}
	}
}

func TestHistogramQuantileNeedsInfBucket(t *testing.T) {
	if got := histogramQuantile(0.95, sortedBuckets(map[string]float64{"1": 10})); !math.IsNaN(got) {
		t.Errorf("without a +Inf bucket got %v, want NaN", got)
	}
}
