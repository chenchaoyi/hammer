package hist

import (
	"math"
	"math/rand/v2"
	"sort"
	"sync"
	"testing"
)

// TestPBT_HistogramMonotonicityAndBounds verifies core statistical invariants
// across randomized distributions in both exact and spilled modes, as well as
// adversarial float64 edge inputs (negative, zero, sub-µs, huge, NaN, ±Inf).
func TestPBT_HistogramMonotonicityAndBounds(t *testing.T) {
	rng := rand.New(rand.NewPCG(20260401, 1337))

	assertSnapshotInvariants := func(t *testing.T, label string, snap Snapshot, wantCount int64) {
		t.Helper()
		if snap.Count != wantCount {
			t.Fatalf("%s: count=%d, want %d", label, snap.Count, wantCount)
		}
		vals := []struct {
			name string
			v    float64
		}{
			{"Min", snap.Min},
			{"Mean", snap.Mean},
			{"P50", snap.P50},
			{"P90", snap.P90},
			{"P95", snap.P95},
			{"P99", snap.P99},
			{"Max", snap.Max},
		}
		for _, item := range vals {
			if math.IsNaN(item.v) || math.IsInf(item.v, 0) {
				t.Fatalf("%s: %s is non-finite (%v)", label, item.name, item.v)
			}
			if item.v < 0 {
				t.Fatalf("%s: %s is negative (%v)", label, item.name, item.v)
			}
		}
		if snap.Count == 0 {
			return
		}
		// Ordering monotonicity: Min <= P50 <= P90 <= P95 <= P99 <= Max.
		if !(snap.Min <= snap.P50 && snap.P50 <= snap.P90 && snap.P90 <= snap.P95 && snap.P95 <= snap.P99 && snap.P99 <= snap.Max) {
			t.Fatalf("%s: monotonicity violated: min=%v p50=%v p90=%v p95=%v p99=%v max=%v",
				label, snap.Min, snap.P50, snap.P90, snap.P95, snap.P99, snap.Max)
		}
		// Mean must lie within [Min, Max] (with tiny floating-point tolerance).
		eps := math.Max(1e-6, snap.Max*1e-9)
		if snap.Mean+eps < snap.Min || snap.Mean-eps > snap.Max {
			t.Fatalf("%s: mean=%v outside [min=%v, max=%v]", label, snap.Mean, snap.Min, snap.Max)
		}
		// Bin counts must be non-negative and sum to Count.
		var binSum int64
		for i, b := range snap.Bins {
			if math.IsNaN(b.LowMs) || math.IsInf(b.LowMs, 0) || math.IsNaN(b.HighMs) || math.IsInf(b.HighMs, 0) {
				t.Fatalf("%s: bin[%d] has non-finite bounds [%v, %v]", label, i, b.LowMs, b.HighMs)
			}
			if b.LowMs > b.HighMs+eps {
				t.Fatalf("%s: bin[%d] inverted bounds [%v, %v]", label, i, b.LowMs, b.HighMs)
			}
			if b.Count < 0 {
				t.Fatalf("%s: bin[%d] negative count %d", label, i, b.Count)
			}
			binSum += b.Count
		}
		if binSum != snap.Count {
			t.Fatalf("%s: sum(Bins)=%d != Count=%d", label, binSum, snap.Count)
		}
	}

	// 1. Exact mode: 200 random distributions of varying sizes & shapes.
	for iter := 0; iter < 200; iter++ {
		tr := New()
		n := 1 + rng.IntN(400)
		mode := iter % 6
		for i := 0; i < n; i++ {
			var v float64
			switch mode {
			case 0: // uniform [0, 1000ms]
				v = rng.Float64() * 1000
			case 1: // exponential / heavy-tailed
				v = -math.Log(1-rng.Float64()*0.9999) * 50
			case 2: // bimodal (fast cache hit + slow DB miss)
				if rng.Float64() < 0.9 {
					v = rng.Float64() * 2
				} else {
					v = 200 + rng.Float64()*800
				}
			case 3: // constant
				v = float64(iter%17) * 0.25
			case 4: // sub-microsecond and negative edge values
				v = (rng.Float64() - 0.3) * 0.01
			case 5: // wide dynamic range (1µs to 10 minutes)
				v = math.Pow(10, rng.Float64()*9-3)
			}
			tr.Record(v)
		}
		assertSnapshotInvariants(t, "exact", tr.Snapshot(), int64(n))
	}

	// 2. Spilled mode: distributions crossing exactLimit (16384).
	for iter := 0; iter < 10; iter++ {
		tr := New()
		n := exactLimit + 1 + rng.IntN(4000)
		for i := 0; i < n; i++ {
			var v float64
			switch iter % 4 {
			case 0:
				v = rng.Float64() * 500
			case 1:
				v = -math.Log(1-rng.Float64()*0.9999) * 10
			case 2:
				v = 0 // all zeros
			case 3:
				// extreme multi-order-of-magnitude values up to 10 hours
				v = math.Pow(10, rng.Float64()*10.5-3)
			}
			tr.Record(v)
		}
		assertSnapshotInvariants(t, "spilled", tr.Snapshot(), int64(n))
	}

	// 3. Adversarial non-finite and overflow-inducing inputs (exact & spilled).
	t.Run("adversarial-float64-exact", func(t *testing.T) {
		tr := New()
		inputs := []float64{
			-100, -0.001, 0, 1e-9, 1e-6, 1.5,
			math.NaN(), math.Inf(1), math.Inf(-1),
			1e15, math.MaxFloat64,
		}
		for _, v := range inputs {
			tr.Record(v)
		}
		snap := tr.Snapshot()
		assertSnapshotInvariants(t, "adversarial-exact", snap, snap.Count)
	})

	t.Run("adversarial-float64-spilled", func(t *testing.T) {
		tr := New()
		for i := 0; i < exactLimit; i++ {
			tr.Record(float64(i%100) + 0.5)
		}
		// Now in spilled mode: inject adversarial values.
		for _, v := range []float64{-5, 0, 1e-9, math.NaN(), math.Inf(1), math.Inf(-1), 1e15, math.MaxFloat64} {
			tr.Record(v)
		}
		snap := tr.Snapshot()
		assertSnapshotInvariants(t, "adversarial-spilled", snap, snap.Count)
	})
}

// TestPBT_SpilledAccuracy verifies that spilled logarithmic histogram
// percentiles stay within 2% relative error of exact nearest-rank truth across
// diverse random positive distributions.
func TestPBT_SpilledAccuracy(t *testing.T) {
	rng := rand.New(rand.NewPCG(99887766, 42))
	const n = exactLimit + 4000

	for dist := 0; dist < 6; dist++ {
		tr := New()
		samples := make([]float64, n)
		for i := 0; i < n; i++ {
			var v float64
			switch dist {
			case 0: // uniform [1, 100]
				v = 1 + rng.Float64()*99
			case 1: // exponential mean 25ms
				v = 0.1 + (-math.Log(1-rng.Float64()*0.9999))*25
			case 2: // log-normal-ish
				v = math.Exp(rng.NormFloat64()*1.2 + 2.0)
			case 3: // bimodal 95% fast, 5% slow
				if rng.Float64() < 0.95 {
					v = 0.5 + rng.Float64()*4.5
				} else {
					v = 100 + rng.Float64()*400
				}
			case 4: // sub-millisecond [0.05, 2.0]
				v = 0.05 + rng.Float64()*1.95
			case 5: // slow [500, 30000]
				v = 500 + rng.Float64()*29500
			}
			samples[i] = v
			tr.Record(v)
		}
		snap := tr.Snapshot()
		sort.Float64s(samples)

		checks := []struct {
			name string
			got  float64
			want float64
		}{
			{"P50", snap.P50, ExactPercentile(samples, 0.50)},
			{"P90", snap.P90, ExactPercentile(samples, 0.90)},
			{"P95", snap.P95, ExactPercentile(samples, 0.95)},
			{"P99", snap.P99, ExactPercentile(samples, 0.99)},
		}
		for _, c := range checks {
			relErr := math.Abs(c.got-c.want) / math.Max(c.want, 1e-6)
			if relErr > 0.02 && math.Abs(c.got-c.want) > 0.002 {
				t.Fatalf("dist %d %s: got %.4fms, exact %.4fms (relErr=%.4f > 2%%)",
					dist, c.name, c.got, c.want, relErr)
			}
		}
	}
}

// TestPBT_ConcurrentSpillAndSnapshot stress-tests concurrent writers crossing
// exactLimit while concurrent readers take live snapshots under -race.
func TestPBT_ConcurrentSpillAndSnapshot(t *testing.T) {
	tr := New()
	const writers = 8
	const perWriter = (exactLimit / writers) + 600
	const total = writers * perWriter

	var wg sync.WaitGroup
	stopReaders := make(chan struct{})

	// Concurrent live snapshot readers.
	var readerWg sync.WaitGroup
	for r := 0; r < 2; r++ {
		readerWg.Add(1)
		go func() {
			defer readerWg.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
					snap := tr.Snapshot()
					if snap.Count > 0 {
						if snap.Min > snap.Max {
							t.Errorf("live snapshot Min=%v > Max=%v", snap.Min, snap.Max)
						}
						if !(snap.Min <= snap.P50 && snap.P50 <= snap.P90 && snap.P90 <= snap.P95 && snap.P95 <= snap.P99 && snap.P99 <= snap.Max) {
							t.Errorf("live snapshot monotonicity broken: min=%v p50=%v p90=%v p95=%v p99=%v max=%v",
								snap.Min, snap.P50, snap.P90, snap.P95, snap.P99, snap.Max)
						}
					}
				}
			}
		}()
	}

	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			rng := rand.New(rand.NewPCG(uint64(id+1), 777))
			for i := 0; i < perWriter; i++ {
				tr.Record(0.01 + rng.Float64()*200)
			}
		}(w)
	}
	wg.Wait()
	close(stopReaders)
	readerWg.Wait()

	final := tr.Snapshot()
	if final.Count != total {
		t.Fatalf("final Count=%d, want %d", final.Count, total)
	}
	var binSum int64
	for _, b := range final.Bins {
		binSum += b.Count
	}
	if binSum != total {
		t.Fatalf("final sum(Bins)=%d, want %d", binSum, total)
	}
	if !(final.Min <= final.P50 && final.P50 <= final.P90 && final.P90 <= final.P95 && final.P95 <= final.P99 && final.P99 <= final.Max) {
		t.Fatalf("final monotonicity broken: %+v", final)
	}
}
