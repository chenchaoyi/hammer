// Package hist provides a low-overhead, bounded-memory latency tracker.
//
// For runs up to exactLimit samples it stores exact float64 millisecond values
// so unit tests and short benchmarks produce exact nearest-rank percentiles.
// Once exactLimit is exceeded it transparently spills into a fixed-memory,
// lock-free atomic logarithmic histogram (~36 KB, <1% max relative error from
// 1µs to >19h), eliminating mutex contention and keeping memory strictly O(1)
// for multi-million-request soak tests.
package hist

import (
	"math"
	"math/bits"
	"sort"
	"sync"
	"sync/atomic"
)

const (
	exactLimit     = 16384
	subBuckets     = 128 // 2^7 linear bins per power-of-2 octave (~0.78% max relative error)
	maxOctaves     = 36  // with 1µs floor covers 1µs..~50 days
	totalBuckets   = maxOctaves * subBuckets
	maxTrackableMs = 1e9 // 1e9 ms (~11.5 days); prevents int64/uint64 ns overflow on pathological inputs
)

type bucketArray [totalBuckets]atomic.Uint64

// Tracker records positive latency samples in milliseconds with O(1) bounded
// memory and a lock-free atomic hot path at scale. Safe for concurrent use.
type Tracker struct {
	spilled atomic.Bool
	buckets atomic.Pointer[bucketArray]

	// Lock-free summary accumulators active once spilled == true.
	count atomic.Int64
	sumNs atomic.Uint64
	minNs atomic.Int64
	maxNs atomic.Int64

	// Exact mode state (used only while count <= exactLimit).
	mu       sync.Mutex
	exact    []float64
	exactSum float64
	exactMin float64
	exactMax float64
}

// Snapshot is an immutable point-in-time view of recorded latencies.
type Snapshot struct {
	Count int64
	Min   float64
	Mean  float64
	P50   float64
	P90   float64
	P95   float64
	P99   float64
	Max   float64
	Bins  []Bin
}

// Bin is one bar of a human-readable latency distribution histogram.
type Bin struct {
	LowMs  float64
	HighMs float64
	Count  int64
}

// New returns an empty latency Tracker.
func New() *Tracker {
	return &Tracker{}
}

// Record adds a single latency sample in milliseconds. Non-finite NaN values
// are ignored; negative values clamp to 0 and extreme values clamp to maxTrackableMs.
func (t *Tracker) Record(ms float64) {
	if math.IsNaN(ms) {
		return
	}
	if ms < 0 {
		ms = 0
	} else if math.IsInf(ms, 1) || ms > maxTrackableMs {
		ms = maxTrackableMs
	}
	if t.spilled.Load() {
		t.recordLockFree(ms)
		return
	}

	t.mu.Lock()
	if t.spilled.Load() {
		t.mu.Unlock()
		t.recordLockFree(ms)
		return
	}

	if len(t.exact) == 0 {
		t.exactMin = ms
		t.exactMax = ms
	} else {
		if ms < t.exactMin {
			t.exactMin = ms
		}
		if ms > t.exactMax {
			t.exactMax = ms
		}
	}
	t.exactSum += ms
	t.exact = append(t.exact, ms)

	if len(t.exact) >= exactLimit {
		t.spillLocked()
	}
	t.mu.Unlock()
}

func (t *Tracker) spillLocked() {
	b := new(bucketArray)
	var sumNs uint64
	minNs := int64(math.MaxInt64)
	var maxNs int64
	for _, v := range t.exact {
		b[bucketIndex(v)].Add(1)
		ns := msToNs(v)
		sumNs += uint64(ns)
		if ns < minNs {
			minNs = ns
		}
		if ns > maxNs {
			maxNs = ns
		}
	}
	if len(t.exact) == 0 {
		minNs = 0
	}
	t.count.Store(int64(len(t.exact)))
	t.sumNs.Store(sumNs)
	t.minNs.Store(minNs)
	t.maxNs.Store(maxNs)
	t.buckets.Store(b)
	t.exact = nil
	t.spilled.Store(true)
}

func (t *Tracker) recordLockFree(ms float64) {
	b := t.buckets.Load()
	b[bucketIndex(ms)].Add(1)
	ns := msToNs(ms)
	t.count.Add(1)
	t.sumNs.Add(uint64(ns))
	atomicMin(&t.minNs, ns)
	atomicMax(&t.maxNs, ns)
}

func msToNs(ms float64) int64 {
	if ms <= 0 || math.IsNaN(ms) {
		return 0
	}
	if math.IsInf(ms, 1) || ms > maxTrackableMs {
		ms = maxTrackableMs
	}
	return int64(math.Round(ms * 1e6))
}

func atomicMin(dst *atomic.Int64, v int64) {
	for {
		cur := dst.Load()
		if v >= cur {
			return
		}
		if dst.CompareAndSwap(cur, v) {
			return
		}
	}
}

func atomicMax(dst *atomic.Int64, v int64) {
	for {
		cur := dst.Load()
		if v <= cur {
			return
		}
		if dst.CompareAndSwap(cur, v) {
			return
		}
	}
}

// RecordAll adds multiple millisecond samples (used by tests).
func (t *Tracker) RecordAll(samples []float64) {
	for _, v := range samples {
		t.Record(v)
	}
}

// Count returns the total number of recorded samples.
func (t *Tracker) Count() int64 {
	if t.spilled.Load() {
		return t.count.Load()
	}
	t.mu.Lock()
	if t.spilled.Load() {
		t.mu.Unlock()
		return t.count.Load()
	}
	n := int64(len(t.exact))
	t.mu.Unlock()
	return n
}

// Snapshot computes summary percentiles and an 8-bin distribution.
func (t *Tracker) Snapshot() Snapshot {
	if t.spilled.Load() {
		return t.snapshotLockFree()
	}

	t.mu.Lock()
	if t.spilled.Load() {
		t.mu.Unlock()
		return t.snapshotLockFree()
	}
	if len(t.exact) == 0 {
		t.mu.Unlock()
		return Snapshot{}
	}
	exactCopy := append([]float64(nil), t.exact...)
	minV, maxV, sumV := t.exactMin, t.exactMax, t.exactSum
	t.mu.Unlock()

	sort.Float64s(exactCopy)
	count := int64(len(exactCopy))
	return Snapshot{
		Count: count,
		Min:   minV,
		Mean:  sumV / float64(count),
		P50:   ExactPercentile(exactCopy, 0.50),
		P90:   ExactPercentile(exactCopy, 0.90),
		P95:   ExactPercentile(exactCopy, 0.95),
		P99:   ExactPercentile(exactCopy, 0.99),
		Max:   maxV,
		Bins:  buildBinsFromExact(exactCopy, minV, maxV, 8),
	}
}

func (t *Tracker) snapshotLockFree() Snapshot {
	count := t.count.Load()
	if count == 0 {
		return Snapshot{}
	}
	b := t.buckets.Load()
	bucketsCopy := make([]uint64, totalBuckets)
	var sumCount int64
	for i := range bucketsCopy {
		c := b[i].Load()
		bucketsCopy[i] = c
		sumCount += int64(c)
	}
	if sumCount > 0 {
		count = sumCount
	}
	minV := float64(t.minNs.Load()) / 1e6
	maxV := float64(t.maxNs.Load()) / 1e6
	if minV > maxV {
		minV = maxV
	}
	meanV := float64(t.sumNs.Load()) / float64(count) / 1e6
	if meanV < minV {
		meanV = minV
	}
	if meanV > maxV {
		meanV = maxV
	}

	return Snapshot{
		Count: count,
		Min:   minV,
		Mean:  meanV,
		P50:   histPercentile(bucketsCopy, count, 0.50, minV, maxV),
		P90:   histPercentile(bucketsCopy, count, 0.90, minV, maxV),
		P95:   histPercentile(bucketsCopy, count, 0.95, minV, maxV),
		P99:   histPercentile(bucketsCopy, count, 0.99, minV, maxV),
		Max:   maxV,
		Bins:  buildBinsFromBuckets(bucketsCopy, minV, maxV, 8),
	}
}

// ExactPercentile returns the q-th percentile (nearest-rank) from a sorted slice.
func ExactPercentile(sorted []float64, q float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	if q < 0 {
		q = 0
	}
	if q > 1 {
		q = 1
	}
	idx := int(q * float64(len(sorted)-1))
	return sorted[idx]
}

// bucketIndex maps milliseconds into [0, totalBuckets-1] using microsecond-based
// power-of-2 octaves with 128 linear sub-buckets per octave (O(1) via bits.Len64).
func bucketIndex(ms float64) int {
	if ms <= 0 || math.IsNaN(ms) {
		return 0
	}
	if math.IsInf(ms, 1) || ms > maxTrackableMs {
		return totalBuckets - 1
	}
	us := uint64(ms * 1000.0)
	if us < subBuckets {
		return int(us)
	}
	// bits.Len64(us) >= 8 because subBuckets == 128 == 1<<7.
	shift := bits.Len64(us) - 8
	oct := shift + 1
	if oct >= maxOctaves {
		return totalBuckets - 1
	}
	sub := int(us>>uint(shift)) - subBuckets
	return oct*subBuckets + sub
}

// bucketMidMs returns the representative millisecond value for bucket idx.
func bucketMidMs(idx int) float64 {
	if idx < subBuckets {
		return float64(idx) / 1000.0
	}
	oct := idx / subBuckets
	sub := idx % subBuckets
	shift := uint(oct - 1)
	lowUs := int64(subBuckets+sub) << shift
	stepUs := int64(1) << shift
	return (float64(lowUs) + float64(stepUs)*0.5) / 1000.0
}

func histPercentile(buckets []uint64, count int64, q, minV, maxV float64) float64 {
	if count == 0 {
		return 0
	}
	target := int64(q*float64(count-1)) + 1
	var seen int64
	for i, c := range buckets {
		if c == 0 {
			continue
		}
		seen += int64(c)
		if seen >= target {
			v := bucketMidMs(i)
			if v < minV {
				v = minV
			}
			if v > maxV {
				v = maxV
			}
			return v
		}
	}
	return maxV
}

func buildBinsFromExact(sorted []float64, minV, maxV float64, numBins int) []Bin {
	if len(sorted) == 0 || numBins <= 0 {
		return nil
	}
	if maxV <= minV {
		return []Bin{{LowMs: minV, HighMs: maxV, Count: int64(len(sorted))}}
	}
	bins := make([]Bin, numBins)
	width := (maxV - minV) / float64(numBins)
	for i := range bins {
		bins[i] = Bin{
			LowMs:  minV + float64(i)*width,
			HighMs: minV + float64(i+1)*width,
		}
	}
	for _, v := range sorted {
		idx := int(math.Floor((v - minV) / width))
		if idx < 0 {
			idx = 0
		}
		if idx >= numBins {
			idx = numBins - 1
		}
		bins[idx].Count++
	}
	return bins
}

func buildBinsFromBuckets(buckets []uint64, minV, maxV float64, numBins int) []Bin {
	if maxV <= minV {
		var total int64
		for _, c := range buckets {
			total += int64(c)
		}
		return []Bin{{LowMs: minV, HighMs: maxV, Count: total}}
	}
	bins := make([]Bin, numBins)
	width := (maxV - minV) / float64(numBins)
	for i := range bins {
		bins[i] = Bin{
			LowMs:  minV + float64(i)*width,
			HighMs: minV + float64(i+1)*width,
		}
	}
	for i, c := range buckets {
		if c == 0 {
			continue
		}
		v := bucketMidMs(i)
		idx := int(math.Floor((v - minV) / width))
		if idx < 0 {
			idx = 0
		}
		if idx >= numBins {
			idx = numBins - 1
		}
		bins[idx].Count += int64(c)
	}
	return bins
}
