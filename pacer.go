package main

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Stage defines one constant-RPS segment in a multi-stage load schedule
// (e.g. -stages "20:10s,50:20s,100:20s").
type Stage struct {
	RPS      int           `json:"rps"`
	Duration time.Duration `json:"duration"`
}

// parseStages parses comma-separated "<rps>:<duration>" pairs.
func parseStages(raw string) ([]Stage, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	stages := make([]Stage, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		rpsStr, durStr, ok := strings.Cut(p, ":")
		if !ok {
			return nil, fmt.Errorf("stage %q must be in '<rps>:<duration>' form (e.g. 50:10s)", p)
		}
		rps, err := strconv.Atoi(strings.TrimSpace(rpsStr))
		if err != nil || rps <= 0 {
			return nil, fmt.Errorf("stage %q has invalid RPS %q", p, rpsStr)
		}
		if time.Second/time.Duration(rps) <= 0 {
			return nil, fmt.Errorf("stage %q RPS %d is too large", p, rps)
		}
		dur, err := time.ParseDuration(strings.TrimSpace(durStr))
		if err != nil || dur <= 0 {
			return nil, fmt.Errorf("stage %q has invalid duration %q", p, durStr)
		}
		var total time.Duration
		for _, st := range stages {
			total += st.Duration
		}
		if dur > time.Duration(math.MaxInt64)-total {
			return nil, fmt.Errorf("stage %q overflows total schedule duration", p)
		}
		stages = append(stages, Stage{RPS: rps, Duration: dur})
	}
	if len(stages) == 0 {
		return nil, fmt.Errorf("no stages parsed from %q", raw)
	}
	return stages, nil
}

// rateSchedule determines the target RPS at any elapsed time in the run.
type rateSchedule struct {
	targetRPS int
	rampUp    time.Duration
	stages    []Stage
}

// totalStageDuration returns the sum of all stage durations (0 when no stages).
func (s rateSchedule) totalStageDuration() time.Duration {
	var total time.Duration
	for _, st := range s.stages {
		total += st.Duration
	}
	return total
}

// rpsAt returns the desired RPS at elapsed duration t, and done=true when a
// staged schedule has finished all stages.
func (s rateSchedule) rpsAt(elapsed time.Duration) (rps int, done bool) {
	if elapsed < 0 {
		elapsed = 0
	}
	if len(s.stages) > 0 {
		var acc time.Duration
		for _, st := range s.stages {
			acc += st.Duration
			if elapsed < acc {
				return st.RPS, false
			}
		}
		return 0, true
	}
	if s.rampUp > 0 && elapsed < s.rampUp {
		start := s.targetRPS / 10
		if start < 1 {
			start = 1
		}
		frac := float64(elapsed) / float64(s.rampUp)
		cur := start + int(float64(s.targetRPS-start)*frac)
		if cur < 1 {
			cur = 1
		}
		return cur, false
	}
	return s.targetRPS, false
}

// runPacedLoop dispatches requests using a high-precision deadline pacer so
// high RPS targets do not lose rate to OS ticker granularity, while supporting
// linear -ramp-up and multi-stage -stages schedules.
//
// It returns (dispatchedCount, stoppedByRequests).
func runPacedLoop(ctx context.Context, sched rateSchedule, maxRequests int64, launch func() bool) (int64, bool) {
	const (
		maxCatchup     = 100 * time.Millisecond
		maxBatchInline = 16 // refresh clock & schedule at least every 16 due dispatches
	)

	start := time.Now()
	next := start
	var dispatched int64

	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()

	for {
		if ctx.Err() != nil {
			return dispatched, false
		}
		now := time.Now()
		rps, done := sched.rpsAt(now.Sub(start))
		if done || rps <= 0 {
			return dispatched, false
		}
		interval := time.Second / time.Duration(rps)
		if interval <= 0 {
			interval = time.Nanosecond
		}

		// Wait until the scheduled deadline for the next request.
		if wait := next.Sub(now); wait > 0 {
			if timer == nil {
				timer = time.NewTimer(wait)
			} else {
				timer.Reset(wait)
			}
			select {
			case <-ctx.Done():
				return dispatched, false
			case <-timer.C:
			}
			now = time.Now()
			rps, done = sched.rpsAt(now.Sub(start))
			if done || rps <= 0 {
				return dispatched, false
			}
			interval = time.Second / time.Duration(rps)
			if interval <= 0 {
				interval = time.Nanosecond
			}
		} else if now.Sub(next) > maxCatchup {
			// Bound catch-up burst after scheduler pauses or slow concurrency saturation.
			next = now
		}

		// Drain all currently due slots (up to maxBatchInline) without extra
		// time.Now() or timer syscalls on high-RPS sub-millisecond schedules.
		for batch := 0; batch < maxBatchInline; batch++ {
			if ctx.Err() != nil {
				return dispatched, false
			}
			if !launch() {
				return dispatched, false
			}
			dispatched++
			if maxRequests > 0 && dispatched >= maxRequests {
				return dispatched, true
			}
			next = next.Add(interval)
			if next.After(now) {
				break
			}
		}
	}
}
