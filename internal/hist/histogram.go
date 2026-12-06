// Package hist provides a low-overhead, bounded-memory latency tracker.
//
// For runs up to exactLimit samples it stores exact float64 millisecond values
// so unit tests and short benchmarks produce exact nearest-rank percentiles.
// Once exactLimit is exceeded it transparently spills into a fixed-memory
// logarithmic histogram (~24 KB, ~0.8% max relative error from 1µs to >1h),
// keeping memory strictly O(1) for multi-million-request soak tests.
package hist

import (
	"math"
	"sort"
	"sync"
)

const (
	exactLimit    = 16384
	subBuckets    = 128 // 2^7 linear bins per power-of-2 octave (~0.78% max relative error)
	subBucketBits = 7
	maxOctaves    = 36 // covers 1ns..~68s in µs-scaled bins; with 1µs floor covers 1µs..~19h
	totalBuckets  = maxOctaves * subBuckets
)

// Tracker records positive latency samples in milliseconds with O(1) bounded
// memory at scale. It is safe for concurrent use.
type Tracker struct {
	mu      sync.Mutex
	exact   []float64
	buckets []uint64 // allocated lazily only after exceeding exactLimit
	count   int64
	sum     float64
	min     float64
	max     float64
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

// Record adds a single latency sample in milliseconds.
func (t *Tracker) Record(ms float64) {
	if ms < 0 {
		ms = 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.count == 0 {
		t.min = ms
		t.max = ms
	} else {
		if ms < t.min {
			t.min = ms
		}
		if ms > t.max {
			t.max = ms
		}
	}
	t.count++
	t.sum += ms

	if t.buckets == nil {
		if len(t.exact) < exactLimit {
			t.exact = append(t.exact, ms)
			return
		}
		// Spill exact slice into fixed-size logarithmic histogram.
		t.buckets = make([]uint64, totalBuckets)
		for _, v := range t.exact {
			t.buckets[bucketIndex(v)]++
		}
		t.exact = nil
	}
	t.buckets[bucketIndex(ms)]++
}

// RecordAll adds multiple millisecond samples (used by tests).
func (t *Tracker) RecordAll(samples []float64) {
	for _, v := range samples {
		t.Record(v)
	}
}

// Count returns the total number of recorded samples.
func (t *Tracker) Count() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.count
}

// Snapshot computes summary percentiles and an optional 8-bin distribution.
func (t *Tracker) Snapshot() Snapshot {
	t.mu.Lock()
	count := t.count
	if count == 0 {
		t.mu.Unlock()
		return Snapshot{}
	}
	minV, maxV, sumV := t.min, t.max, t.sum
	var exactCopy []float64
	var bucketsCopy []uint64
	if t.buckets == nil {
		exactCopy = append([]float64(nil), t.exact...)
	} else {
		bucketsCopy = append([]uint64(nil), t.buckets...)
	}
	t.mu.Unlock()

	snap := Snapshot{
		Count: count,
		Min:   minV,
		Mean:  sumV / float64(count),
		Max:   maxV,
	}

	if exactCopy != nil {
		sort.Float64s(exactCopy)
		snap.P50 = ExactPercentile(exactCopy, 0.50)
		snap.P90 = ExactPercentile(exactCopy, 0.90)
		snap.P95 = ExactPercentile(exactCopy, 0.95)
		snap.P99 = ExactPercentile(exactCopy, 0.99)
		snap.Bins = buildBinsFromExact(exactCopy, minV, maxV, 8)
		return snap
	}

	snap.P50 = histPercentile(bucketsCopy, count, 0.50, minV, maxV)
	snap.P90 = histPercentile(bucketsCopy, count, 0.90, minV, maxV)
	snap.P95 = histPercentile(bucketsCopy, count, 0.95, minV, maxV)
	snap.P99 = histPercentile(bucketsCopy, count, 0.99, minV, maxV)
	snap.Bins = buildBinsFromBuckets(bucketsCopy, minV, maxV, 8)
	return snap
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
// power-of-2 octaves with 128 linear sub-buckets per octave.
func bucketIndex(ms float64) int {
	us := int64(ms * 1000.0)
	if us <= 0 {
		return 0
	}
	if us < subBuckets {
		return int(us)
	}
	// Find highest set bit of us.
	oct := 0
	v := us
	for v >= subBuckets*2 {
		v >>= 1
		oct++
	}
	oct++ // octave 0 is [0, subBuckets)
	if oct >= maxOctaves {
		return totalBuckets - 1
	}
	sub := int(v) - subBuckets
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
