package hist

import (
	"math"
	"testing"
)

func TestTracker_exactMode(t *testing.T) {
	tr := New()
	tr.RecordAll([]float64{30, 10, 20})
	s := tr.Snapshot()
	if s.Count != 3 || s.Min != 10 || s.Mean != 20 || s.Max != 30 {
		t.Fatalf("unexpected basic stats: %+v", s)
	}
	if s.P50 != 20 || s.P90 != 20 || s.P95 != 20 || s.P99 != 20 {
		t.Errorf("unexpected percentiles: %+v", s)
	}
	if len(s.Bins) != 8 {
		t.Errorf("bins = %d; want 8", len(s.Bins))
	}
}

func TestTracker_spillsToBoundedHistogramWithHighAccuracy(t *testing.T) {
	tr := New()
	const n = exactLimit + 5000 // forces spill into log-linear buckets
	for i := 1; i <= n; i++ {
		// Uniform distribution over [1ms, 1000ms]
		ms := 1.0 + 999.0*float64(i-1)/float64(n-1)
		tr.Record(ms)
	}
	if tr.buckets == nil || tr.exact != nil {
		t.Fatal("expected tracker to spill exact slice into bounded histogram")
	}
	s := tr.Snapshot()
	if s.Count != n {
		t.Fatalf("count = %d; want %d", s.Count, n)
	}
	// Expected p50 ≈ 500.5, p95 ≈ 950.05, p99 ≈ 990.01; require < 1.5% relative error.
	checkRel := func(name string, got, want float64) {
		rel := math.Abs(got-want) / want
		if rel > 0.015 {
			t.Errorf("%s = %.2f; want %.2f (±1.5%%, got %.2f%%)", name, got, want, rel*100)
		}
	}
	checkRel("p50", s.P50, 500.5)
	checkRel("p90", s.P90, 900.1)
	checkRel("p95", s.P95, 950.05)
	checkRel("p99", s.P99, 990.01)
}
