package hist

import (
	"math"
	"sync"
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

func TestTracker_spillsToLockFreeHistogramWithHighAccuracy(t *testing.T) {
	tr := New()
	const n = exactLimit + 5000
	for i := 1; i <= n; i++ {
		ms := 1.0 + 999.0*float64(i-1)/float64(n-1)
		tr.Record(ms)
	}
	if !tr.spilled.Load() || tr.buckets.Load() == nil {
		t.Fatal("expected tracker to spill exact slice into lock-free atomic histogram")
	}
	s := tr.Snapshot()
	if s.Count != n {
		t.Fatalf("count = %d; want %d", s.Count, n)
	}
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

func TestTracker_concurrentSpillAndSnapshotRaceFree(t *testing.T) {
	tr := New()
	var wg sync.WaitGroup
	const workers = 8
	const perWorker = exactLimit/workers + 500
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				tr.Record(float64(id+1) + float64(i%50))
				if i%1000 == 0 {
					_ = tr.Snapshot()
				}
			}
		}(w)
	}
	wg.Wait()
	if got, want := tr.Count(), int64(workers*perWorker); got != want {
		t.Errorf("Count = %d; want %d", got, want)
	}
}

func BenchmarkTracker_LockFreeRecord(b *testing.B) {
	tr := New()
	// Pre-spill so benchmark measures the lock-free steady-state hot path.
	for i := 0; i < exactLimit; i++ {
		tr.Record(12.5)
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			tr.Record(23.4)
		}
	})
}
