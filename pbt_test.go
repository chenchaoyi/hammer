package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/quick"
	"time"
	"unicode/utf8"

	"github.com/chenchaoyi/hammer/internal/hist"
	"github.com/chenchaoyi/hammer/profile"
)

// TestPBT_WorkerPoolInvariants verifies bounded concurrency cap, exact task
// execution conservation, worker reuse, and clean shutdown without goroutine leaks.
func TestPBT_WorkerPoolInvariants(t *testing.T) {
	rng := rand.New(rand.NewPCG(20260402, 101))
	maxWorkerChoices := []int{0, 1, 2, 4, 8, 16}

	for iter := 0; iter < 40; iter++ {
		maxW := maxWorkerChoices[rng.IntN(len(maxWorkerChoices))]
		nTasks := 1 + rng.IntN(80)
		cancelAt := -1
		if rng.IntN(3) == 0 && maxW > 0 {
			cancelAt = rng.IntN(nTasks)
		}

		var (
			inFlight atomic.Int64
			peak     atomic.Int64
			executed atomic.Int64
			recTrue  atomic.Int64
			recFalse atomic.Int64
		)

		wp := newWorkerPoolWithIdle(maxW, 50*time.Millisecond, func(rec bool) {
			cur := inFlight.Add(1)
			for {
				p := peak.Load()
				if cur <= p || peak.CompareAndSwap(p, cur) {
					break
				}
			}
			time.Sleep(time.Duration(rand.IntN(300)) * time.Microsecond)
			inFlight.Add(-1)
			executed.Add(1)
			if rec {
				recTrue.Add(1)
			} else {
				recFalse.Add(1)
			}
		})

		ctx, cancel := context.WithCancel(context.Background())
		var submitted, wantTrue, wantFalse int64
		for i := 0; i < nTasks; i++ {
			if i == cancelAt {
				cancel()
			}
			rec := i%2 == 0
			if wp.Submit(ctx, rec) {
				submitted++
				if rec {
					wantTrue++
				} else {
					wantFalse++
				}
			}
		}
		wp.WaitTasks()
		wp.Close()
		cancel()

		if executed.Load() != submitted {
			t.Fatalf("iter %d (maxW=%d): executed=%d != submitted=%d", iter, maxW, executed.Load(), submitted)
		}
		if recTrue.Load() != wantTrue || recFalse.Load() != wantFalse {
			t.Fatalf("iter %d: record counts (%d,%d) != want (%d,%d)",
				iter, recTrue.Load(), recFalse.Load(), wantTrue, wantFalse)
		}
		if maxW > 0 && peak.Load() > int64(maxW) {
			t.Fatalf("iter %d: peak concurrency %d exceeded maxWorkers=%d", iter, peak.Load(), maxW)
		}
		if maxW > 0 && wp.spawned.Load() > int64(maxW) {
			t.Fatalf("iter %d: spawned workers %d exceeded maxWorkers=%d", iter, wp.spawned.Load(), maxW)
		}
	}

	// Verify worker reuse: 200 sequential tasks should reuse ~1 worker, not spawn 200.
	baseGoroutines := runtime.NumGoroutine()
	var doneCount atomic.Int64
	wp := newWorkerPoolWithIdle(0, 50*time.Millisecond, func(bool) {
		doneCount.Add(1)
	})
	ctx := context.Background()
	for i := 0; i < 200; i++ {
		if !wp.Submit(ctx, true) {
			t.Fatalf("Submit %d returned false", i)
		}
		wp.WaitTasks()
	}
	wp.Close()
	if doneCount.Load() != 200 {
		t.Fatalf("sequential doneCount=%d, want 200", doneCount.Load())
	}
	if wp.spawned.Load() > 5 {
		t.Fatalf("worker reuse failed: spawned %d workers for 200 sequential tasks", wp.spawned.Load())
	}
	time.Sleep(30 * time.Millisecond)
	if after := runtime.NumGoroutine(); after > baseGoroutines+10 {
		t.Fatalf("possible goroutine leak: before=%d after=%d", baseGoroutines, after)
	}
}

// TestPBT_CounterAccountingAndPooling verifies conservation invariants across
// randomized mixes of HTTP outcomes, assertions, concurrency, and transport flags
// while stress-testing pooled reqTrace, preparedCall, and inspectBufPool under -race.
func TestPBT_CounterAccountingAndPooling(t *testing.T) {
	rng := rand.New(rand.NewPCG(314159, 271828))

	var reqSeq atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := reqSeq.Add(1)
		switch r.URL.Path {
		case "/ok":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"code":0,"seq":%d,"status":"ok"}`, n)
		case "/flaky":
			switch n % 5 {
			case 0:
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"code":500,"status":"err"}`))
			case 1:
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`not found`))
			case 2:
				// Status 200 but assertion-failing JSON body.
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"code":1,"status":"bad"}`))
			default:
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"code":0,"status":"ok"}`))
			}
		case "/redirect":
			http.Redirect(w, r, "/ok", http.StatusFound)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	for iter := 0; iter < 15; iter++ {
		disableTrace := iter%2 == 0
		disableComp := iter%3 == 0
		disableKA := iter%5 == 0
		maxConc := []int{0, 2, 4, 8}[iter%4]
		nReqs := 20 + rng.IntN(40)

		rawProfile := fmt.Sprintf(`[
			{"Name":"ok","Weight":3,"Method":"GET","URL":"%s/ok","ExpectContains":"ok","ExpectJSON":{"code":"0"}},
			{"Name":"flaky","Weight":2,"Method":"POST","URL":"%s/flaky","Body":"{\"n\":{{ seq }}}","Type":"REST","ExpectJSON":{"code":"0"}},
			{"Name":"redir","Weight":1,"Method":"GET","URL":"%s/redirect"}
		]`, srv.URL, srv.URL, srv.URL)

		prof, err := profile.LoadFromReader(strings.NewReader(rawProfile))
		if err != nil {
			t.Fatalf("iter %d load profile: %v", iter, err)
		}
		opts := transportOptions{
			disableTrace:       disableTrace,
			disableCompression: disableComp,
			disableKeepAlive:   disableKA,
			maxConcurrency:     maxConc,
		}
		c, err := newCounterWithOptions(prof, 5*time.Second, time.Second, opts, false, nil)
		if err != nil {
			t.Fatalf("iter %d newCounterWithOptions: %v", iter, err)
		}
		c.quiet = true

		ctx := context.Background()
		wp := newWorkerPool(maxConc, func(rec bool) {
			c.hammerRequest(ctx, rec)
		})
		// Warmup (unrecorded)
		for i := 0; i < 5; i++ {
			wp.Submit(ctx, false)
		}
		wp.WaitTasks()

		start := time.Now()
		for i := 0; i < nReqs; i++ {
			wp.Submit(ctx, true)
		}
		wp.WaitTasks()
		wp.Close()
		end := time.Now()
		c.Close()

		rep := c.buildJSONReport(start, end, 100, "pbt")

		// Accounting conservation: Sent == Received + Errors + Canceled.
		if rep.Sent != int64(nReqs) {
			t.Fatalf("iter %d: Sent=%d, want %d", iter, rep.Sent, nReqs)
		}
		if rep.Sent != rep.Received+rep.Errors+rep.Canceled {
			t.Fatalf("iter %d: accounting conservation broken: sent=%d != recv=%d + err=%d + canceled=%d",
				iter, rep.Sent, rep.Received, rep.Errors, rep.Canceled)
		}
		// ErrorRate formula invariant.
		denom := rep.Received + rep.Errors
		wantErrRate := 0.0
		if denom > 0 {
			wantErrRate = float64(rep.Errors) / float64(denom)
		}
		if math.Abs(rep.ErrorRate-wantErrRate) > 1e-12 {
			t.Fatalf("iter %d: ErrorRate=%v, want %v", iter, rep.ErrorRate, wantErrRate)
		}
		// Status code histogram consistency.
		var statusSum int64
		for _, sb := range rep.StatusCodes {
			statusSum += sb.Count
		}
		if statusSum > rep.Sent || rep.Received > statusSum {
			t.Fatalf("iter %d: statusSum=%d inconsistent with sent=%d recv=%d", iter, statusSum, rep.Sent, rep.Received)
		}
		// ErrorSamples bounded.
		if len(rep.ErrorSamples) > maxErrorSamples {
			t.Fatalf("iter %d: len(ErrorSamples)=%d > %d", iter, len(rep.ErrorSamples), maxErrorSamples)
		}
		for _, es := range rep.ErrorSamples {
			if es.Count <= 0 {
				t.Fatalf("iter %d: ErrorSample with non-positive count: %+v", iter, es)
			}
		}
		// Per-call conservation.
		var callRecv, callErr int64
		for _, pc := range rep.PerCall {
			callRecv += pc.Count
			callErr += pc.Errors
		}
		if callRecv != rep.Received || callErr != rep.Errors {
			t.Fatalf("iter %d: per-call totals (%d,%d) != global (%d,%d)",
				iter, callRecv, callErr, rep.Received, rep.Errors)
		}
		// When disableTrace is true, TimingMs must be nil.
		if disableTrace && rep.TimingMs != nil {
			t.Fatalf("iter %d: expected nil TimingMs with disableTrace=true, got %+v", iter, rep.TimingMs)
		}
	}
}

// TestPBT_PreparedCallEquivalence verifies that the zero-alloc preparedCall
// fast path sends the exact same HTTP method, Host, URI, headers (including
// multi-value and overrides), and body as the dynamic request builder.
func TestPBT_PreparedCallEquivalence(t *testing.T) {
	type capturedReq struct {
		Method string
		Host   string
		URI    string
		Header http.Header
		Body   string
	}
	var (
		mu       sync.Mutex
		captured capturedReq
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		captured = capturedReq{
			Method: r.Method,
			Host:   r.Host,
			URI:    r.URL.RequestURI(),
			Header: r.Header.Clone(),
			Body:   string(b),
		}
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	rng := rand.New(rand.NewPCG(808080, 909090))
	methods := []string{"GET", "POST", "PUT", "PATCH", "DELETE"}
	ctypes := []string{"", "REST", "WWW", "application/xml"}

	for iter := 0; iter < 50; iter++ {
		method := methods[rng.IntN(len(methods))]
		ctype := ctypes[rng.IntN(len(ctypes))]
		body := ""
		if rng.IntN(2) == 0 {
			body = fmt.Sprintf(`{"iter":%d}`, iter)
		}
		var hdrs []profile.HeaderKV
		if rng.IntN(2) == 0 {
			hdrs = append(hdrs, profile.HeaderKV{Key: "X-Custom", Value: "v1"})
			hdrs = append(hdrs, profile.HeaderKV{Key: "X-Custom", Value: "v2"})
		}
		if rng.IntN(3) == 0 {
			hdrs = append(hdrs, profile.HeaderKV{Key: "User-Agent", Value: "custom-ua/1"})
		}
		if rng.IntN(3) == 0 {
			hdrs = append(hdrs, profile.HeaderKV{Key: "Content-Type", Value: "text/custom"})
		}
		if rng.IntN(3) == 0 {
			hdrs = append(hdrs, profile.HeaderKV{Key: "Host", Value: "virtual.example.test"})
		}

		// Static profile (hits preparedCall fast path).
		staticProf, err := profile.SingleCallWithHeaderList(method, srv.URL+"/item?a=1", body, ctype, hdrs)
		if err != nil {
			t.Fatalf("iter %d static profile: %v", iter, err)
		}
		// Dynamic profile (trivial URL template forces dynamic builder path).
		dynProf, err := profile.SingleCallWithHeaderList(method, srv.URL+`/item?a={{ "1" }}`, body, ctype, hdrs)
		if err != nil {
			t.Fatalf("iter %d dynamic profile: %v", iter, err)
		}

		cStatic, err := newCounter(staticProf, 5*time.Second, time.Second, "", false, false, nil)
		if err != nil {
			t.Fatalf("iter %d static counter: %v", iter, err)
		}
		cDyn, err := newCounter(dynProf, 5*time.Second, time.Second, "", false, false, nil)
		if err != nil {
			t.Fatalf("iter %d dyn counter: %v", iter, err)
		}
		if cStatic.singlePrep == nil {
			t.Fatalf("iter %d expected preparedCall to be active for static profile", iter)
		}
		if cDyn.singlePrep != nil {
			t.Fatalf("iter %d expected preparedCall to be nil for dynamic URL profile", iter)
		}

		cStatic.hammer(context.Background())
		mu.Lock()
		gotStatic := captured
		mu.Unlock()

		cDyn.hammer(context.Background())
		mu.Lock()
		gotDyn := captured
		mu.Unlock()

		cStatic.Close()
		cDyn.Close()

		if gotStatic.Method != gotDyn.Method || gotStatic.Host != gotDyn.Host || gotStatic.URI != gotDyn.URI || gotStatic.Body != gotDyn.Body {
			t.Fatalf("iter %d static vs dynamic mismatch:\nstatic: %+v\ndyn:    %+v", iter, gotStatic, gotDyn)
		}
		for _, k := range []string{"User-Agent", "Content-Type", "X-Custom"} {
			sv := gotStatic.Header.Values(k)
			dv := gotDyn.Header.Values(k)
			if strings.Join(sv, "|") != strings.Join(dv, "|") {
				t.Fatalf("iter %d header %s mismatch: static=%v dyn=%v", iter, k, sv, dv)
			}
		}
	}
}

// TestPBT_PacerSchedule verifies ramp-up monotonicity, stages roundtrip &
// duration math, and exact maxRequests capping under high-RPS sub-ms pacing.
func TestPBT_PacerSchedule(t *testing.T) {
	// 1. Ramp-up monotonicity.
	if err := quick.Check(func(rawRPS uint16, rawRampSec uint8, rawA, rawB uint16) bool {
		rps := int(rawRPS%10000) + 1
		ramp := time.Duration(int(rawRampSec%60)+1) * time.Second
		t1 := time.Duration(rawA) * time.Millisecond
		t2 := time.Duration(rawB) * time.Millisecond
		if t1 > t2 {
			t1, t2 = t2, t1
		}
		sched := rateSchedule{targetRPS: rps, rampUp: ramp}
		r1, d1 := sched.rpsAt(t1)
		r2, d2 := sched.rpsAt(t2)
		if d1 || d2 {
			return false
		}
		if r1 < 1 || r1 > r2 || r2 > rps {
			return false
		}
		rEnd, dEnd := sched.rpsAt(ramp)
		return !dEnd && rEnd == rps
	}, &quick.Config{MaxCount: 500}); err != nil {
		t.Fatalf("ramp-up monotonicity failed: %v", err)
	}

	// 2. Stages parse/format roundtrip & boundary checks.
	rng := rand.New(rand.NewPCG(112233, 445566))
	for iter := 0; iter < 100; iter++ {
		n := 1 + rng.IntN(6)
		var parts []string
		var wantTotal time.Duration
		wantStages := make([]Stage, 0, n)
		for i := 0; i < n; i++ {
			rps := 1 + rng.IntN(5000)
			dur := time.Duration(1+rng.IntN(30)) * time.Second
			parts = append(parts, fmt.Sprintf("%d:%s", rps, dur))
			wantStages = append(wantStages, Stage{RPS: rps, Duration: dur})
			wantTotal += dur
		}
		parsed, err := parseStages(strings.Join(parts, ","))
		if err != nil {
			t.Fatalf("iter %d parseStages: %v", iter, err)
		}
		if len(parsed) != len(wantStages) {
			t.Fatalf("iter %d stage count %d != %d", iter, len(parsed), len(wantStages))
		}
		sched := rateSchedule{stages: parsed}
		if sched.totalStageDuration() != wantTotal {
			t.Fatalf("iter %d totalStageDuration=%v != %v", iter, sched.totalStageDuration(), wantTotal)
		}
		// At elapsed = total, schedule must report done=true.
		if _, done := sched.rpsAt(wantTotal); !done {
			t.Fatalf("iter %d expected done=true at totalStageDuration", iter)
		}
		// Just before total, schedule must report done=false and last stage's RPS.
		if r, done := sched.rpsAt(wantTotal - time.Nanosecond); done || r != wantStages[n-1].RPS {
			t.Fatalf("iter %d at total-1ns: rps=%d done=%v, want (%d, false)", iter, r, done, wantStages[n-1].RPS)
		}
	}

	// 3. High-RPS runPacedLoop with exact maxRequests cap (exercises batching).
	for iter := 0; iter < 20; iter++ {
		targetRPS := 2000 + rng.IntN(50000)
		maxN := int64(1 + rng.IntN(40))
		var launched int64
		dispatched, stoppedByReq := runPacedLoop(context.Background(), rateSchedule{targetRPS: targetRPS}, maxN, func() bool {
			launched++
			return true
		})
		if !stoppedByReq || dispatched != maxN || launched != maxN {
			t.Fatalf("iter %d (rps=%d, maxN=%d): got dispatched=%d launched=%d stoppedByReq=%v",
				iter, targetRPS, maxN, dispatched, launched, stoppedByReq)
		}
	}
}

// TestPBT_CheckExpectJSON verifies checkExpectJSONBytes on randomly generated
// nested JSON trees, pretty-printing variations, perturbations, and garbage.
func TestPBT_CheckExpectJSON(t *testing.T) {
	rng := rand.New(rand.NewPCG(98765, 54321))

	for iter := 0; iter < 150; iter++ {
		code := rng.IntN(1000)
		flag := rng.IntN(2) == 0
		label := fmt.Sprintf("item-%d", rng.IntN(10000))
		arrItem := rng.IntN(500)
		doc := map[string]any{
			"code": code,
			"ok":   flag,
			"meta": map[string]any{
				"label": label,
				"empty": nil,
			},
			"items": []any{
				map[string]any{"id": arrItem},
				map[string]any{"id": arrItem + 1},
			},
		}
		var raw []byte
		var err error
		if iter%2 == 0 {
			raw, err = json.Marshal(doc)
		} else {
			raw, err = json.MarshalIndent(doc, "", "  ")
		}
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		expect := map[string]string{
			"code":       strconv.Itoa(code),
			"ok":         strconv.FormatBool(flag),
			"meta.label": label,
			"meta.empty": "null",
			"items.0.id": strconv.Itoa(arrItem),
			"items.1.id": strconv.Itoa(arrItem + 1),
		}
		if err := checkExpectJSONBytes(raw, expect); err != nil {
			t.Fatalf("iter %d valid expectations failed: %v", iter, err)
		}

		// Perturb one field: must fail.
		bad := map[string]string{"items.0.id": strconv.Itoa(arrItem + 999)}
		if err := checkExpectJSONBytes(raw, bad); err == nil {
			t.Fatalf("iter %d perturbed expectation unexpectedly passed", iter)
		}
		// Out-of-bounds array index: must fail without panic.
		oob := map[string]string{"items.99.id": "0"}
		if err := checkExpectJSONBytes(raw, oob); err == nil {
			t.Fatalf("iter %d OOB expectation unexpectedly passed", iter)
		}
	}

	// Adversarial arbitrary bytes must never panic.
	if err := quick.Check(func(raw []byte, path, want string) bool {
		if path == "" {
			return true
		}
		_ = checkExpectJSONBytes(raw, map[string]string{path: want})
		return true
	}, &quick.Config{MaxCount: 400}); err != nil {
		t.Fatalf("checkExpectJSONBytes panicked: %v", err)
	}
}

// TestPBT_CompareAndSLOInvariants verifies identity, delta antisymmetry,
// zero-sample failure safety, and panic-free text/markdown rendering.
func TestPBT_CompareAndSLOInvariants(t *testing.T) {
	rng := rand.New(rand.NewPCG(654321, 123456))

	randReport := func() *JSONReport {
		p50 := 1 + rng.Float64()*50
		p95 := p50 + rng.Float64()*50
		p99 := p95 + rng.Float64()*50
		return &JSONReport{
			AchievedRPS: 10 + rng.Float64()*500,
			ErrorRate:   rng.Float64() * 0.2,
			LatencyMs: LatencyReport{
				Samples: int64(10 + rng.IntN(1000)),
				Min:     p50 * 0.5,
				Mean:    p50 * 1.1,
				P50:     p50,
				P90:     (p50 + p95) / 2,
				P95:     p95,
				P99:     p99,
				Max:     p99 * 1.2,
			},
			PerCall: []CallReport{
				{Name: "a", Method: "GET", URL: "http://x/a", Count: 50, Errors: int64(rng.IntN(5)), P95Ms: p95, P99Ms: p99},
				{Name: "b", Method: "POST", URL: "http://x/b", Count: 30, Errors: int64(rng.IntN(5)), P95Ms: p95 * 1.1, P99Ms: p99 * 1.1},
			},
		}
	}

	strictThr := compareThresholds{
		maxP50RegressionPct: 0,
		maxP95RegressionPct: 0,
		maxP99RegressionPct: 0,
		maxRPSDropPct:       0,
		maxErrorDelta:       0,
	}

	for iter := 0; iter < 100; iter++ {
		a := randReport()
		b := randReport()

		// 1. Identity: compare(a, a) has zero deltas and passes 0% regression limits.
		same := buildCompareReport("a.json", "a.json", a, a, strictThr)
		for _, m := range same.Metrics {
			if m.Delta != 0 || m.DeltaPct != 0 {
				t.Fatalf("iter %d identity non-zero delta for %s: %+v", iter, m.Name, m)
			}
		}
		if same.Checks == nil || !same.Checks.Passed {
			t.Fatalf("iter %d identity check unexpectedly failed: %+v", iter, same.Checks)
		}

		// 2. Antisymmetry: Delta(a->b) == -Delta(b->a).
		ab := buildCompareReport("a.json", "b.json", a, b, compareThresholds{
			maxP50RegressionPct: -1, maxP95RegressionPct: -1, maxP99RegressionPct: -1,
			maxRPSDropPct: -1, maxErrorDelta: -1,
		})
		ba := buildCompareReport("b.json", "a.json", b, a, compareThresholds{
			maxP50RegressionPct: -1, maxP95RegressionPct: -1, maxP99RegressionPct: -1,
			maxRPSDropPct: -1, maxErrorDelta: -1,
		})
		for i := range ab.Metrics {
			if math.Abs(ab.Metrics[i].Delta+ba.Metrics[i].Delta) > 1e-9 {
				t.Fatalf("iter %d antisymmetry violated for %s: %v vs %v",
					iter, ab.Metrics[i].Name, ab.Metrics[i].Delta, ba.Metrics[i].Delta)
			}
		}

		// 3. Rendering both text and markdown must never panic and must be non-empty.
		var txtBuf, mdBuf bytes.Buffer
		renderCompareText(&txtBuf, ab)
		renderCompareMarkdown(&mdBuf, ab)
		if txtBuf.Len() == 0 || mdBuf.Len() == 0 {
			t.Fatalf("iter %d empty rendered compare output", iter)
		}

		// 4. Zero-sample safety: current with 0 samples MUST fail latency SLO and compare checks.
		zeroCurr := *b
		zeroCurr.LatencyMs = LatencyReport{Samples: 0}
		zeroComp := buildCompareReport("a.json", "zero.json", a, &zeroCurr, compareThresholds{
			maxP50RegressionPct: -1, maxP95RegressionPct: -1, maxP99RegressionPct: 500,
			maxRPSDropPct: -1, maxErrorDelta: -1,
		})
		if zeroComp.Checks == nil || zeroComp.Checks.Passed {
			t.Fatalf("iter %d zero-sample current passed compare p99 regression check", iter)
		}
		sloRes := (thresholds{maxErrorRate: -1, maxP99: 10 * time.Second}).evaluate(&zeroCurr)
		if sloRes == nil || sloRes.Passed {
			t.Fatalf("iter %d zero-sample report passed SLO max-p99 check", iter)
		}
	}
}

// TestPBT_FromCurlRoundtrip verifies that randomly generated curl commands
// parse cleanly and produce valid hammer profile JSON loadable by profile.LoadFromReader
// with preserved method, URL, headers, and body — and that arbitrary garbage never panics.
func TestPBT_FromCurlRoundtrip(t *testing.T) {
	rng := rand.New(rand.NewPCG(707070, 808080))
	methods := []string{"GET", "POST", "PUT", "PATCH", "DELETE"}

	for iter := 0; iter < 120; iter++ {
		method := methods[rng.IntN(len(methods))]
		targetURL := fmt.Sprintf("https://api.example.com/v1/r/%d?a=%d&b=hello", iter, rng.IntN(999))
		wantHeaders := map[string]string{}
		parts := []string{"curl"}
		if iter%3 == 0 {
			parts = append(parts, "-k")
		}
		parts = append(parts, "-X", method, shellQuote(targetURL))

		nHdr := rng.IntN(4)
		for h := 0; h < nHdr; h++ {
			k := fmt.Sprintf("X-Hdr-%d", h)
			v := fmt.Sprintf("val:%d space", rng.IntN(500))
			wantHeaders[k] = v
			parts = append(parts, "-H", shellQuote(k+": "+v))
		}
		wantBody := ""
		if method != "GET" && rng.IntN(2) == 0 {
			wantBody = fmt.Sprintf(`{"id":%d,"msg":"hello 'world'"}`, iter)
			parts = append(parts, "-d", shellQuote(wantBody))
		}

		// Randomly mix short flags and GNU "--opt=value" syntax.
		if iter%5 == 0 {
			parts = []string{"curl", "--request=" + method, "--url=" + shellQuote(targetURL)}
			if iter%3 == 0 {
				parts = append(parts, "--insecure")
			}
			for h := 0; h < nHdr; h++ {
				k := fmt.Sprintf("X-Hdr-%d", h)
				parts = append(parts, "--header="+shellQuote(k+": "+wantHeaders[k]))
			}
			if wantBody != "" {
				parts = append(parts, "--data-raw="+shellQuote(wantBody))
			}
		}

		// Randomly join with line continuations.
		sep := " "
		if iter%4 == 0 {
			sep = " \\\n  "
		}
		cmd := strings.Join(parts, sep)

		tokens, err := splitShellWords(cmd)
		if err != nil {
			t.Fatalf("iter %d splitShellWords(%q): %v", iter, cmd, err)
		}
		parsed, err := parseCurlTokens(tokens)
		if err != nil {
			t.Fatalf("iter %d parseCurlTokens: %v", iter, err)
		}

		// Roundtrip through JSON array -> profile.LoadFromReader.
		jsonBytes, err := json.Marshal([]*profile.Call{parsed.Call})
		if err != nil {
			t.Fatalf("iter %d marshal profile: %v", iter, err)
		}
		prof, err := profile.LoadFromReader(bytes.NewReader(jsonBytes))
		if err != nil {
			t.Fatalf("iter %d LoadFromReader: %v (json=%s)", iter, err, string(jsonBytes))
		}
		got := prof.Calls()[0]
		if got.Method != method {
			t.Fatalf("iter %d Method=%q, want %q", iter, got.Method, method)
		}
		if got.URL != targetURL {
			t.Fatalf("iter %d URL=%q, want %q", iter, got.URL, targetURL)
		}
		if got.Body != wantBody {
			t.Fatalf("iter %d Body=%q, want %q", iter, got.Body, wantBody)
		}
		for k, wantV := range wantHeaders {
			if got.Headers[k] != wantV {
				t.Fatalf("iter %d Header[%q]=%q, want %q", iter, k, got.Headers[k], wantV)
			}
		}

		// formatHammerCommand must produce a non-empty command containing the URL.
		cliCmd := formatHammerCommand(parsed)
		if !strings.Contains(cliCmd, targetURL) {
			t.Fatalf("iter %d formatHammerCommand missing URL: %s", iter, cliCmd)
		}
	}

	// Sort sanity + arbitrary random input must never panic.
	if err := quick.Check(func(raw string) bool {
		toks, err := splitShellWords(raw)
		if err == nil {
			_, _ = parseCurlTokens(toks)
		}
		return true
	}, &quick.Config{MaxCount: 500}); err != nil {
		t.Fatalf("from-curl panicked on random input: %v", err)
	}
	_ = sort.StringsAreSorted // keep import clean if needed
}

// TestPBT_TruncateUTF8AndFlags verifies UTF-8 safe error truncation and
// transport-level -disable-compression / negative-elapsed pacer edge cases.
func TestPBT_TruncateUTF8AndFlags(t *testing.T) {
	// 1. truncateUTF8 must always preserve valid UTF-8 and respect maxBytes+3.
	alphabet := []rune("abcXYZ0123测试错误🎉🚀日本語")
	rng := rand.New(rand.NewPCG(4444, 5555))
	for iter := 0; iter < 300; iter++ {
		nRunes := rng.IntN(200)
		var sb strings.Builder
		for i := 0; i < nRunes; i++ {
			sb.WriteRune(alphabet[rng.IntN(len(alphabet))])
		}
		in := sb.String()
		maxB := 1 + rng.IntN(250)
		out := truncateUTF8(in, maxB)
		if !utf8.ValidString(out) {
			t.Fatalf("iter %d truncateUTF8 produced invalid UTF-8: %q", iter, out)
		}
		if len(in) <= maxB && out != in {
			t.Fatalf("iter %d short string was modified: got %q, want %q", iter, out, in)
		}
		if len(in) > maxB {
			if !strings.HasSuffix(out, "...") || len(out) > maxB+3 {
				t.Fatalf("iter %d truncated string out of bounds (len=%d, max=%d): %q", iter, len(out), maxB, out)
			}
		}
	}

	// 2. Negative elapsed in rpsAt and stage duration overflow rejection.
	sched := rateSchedule{targetRPS: 100, rampUp: 5 * time.Second}
	if r, done := sched.rpsAt(-10 * time.Second); done || r < 1 || r > 100 {
		t.Fatalf("negative elapsed rpsAt: r=%d done=%v", r, done)
	}
	if _, err := parseStages("10:2000000h,10:2000000h"); err == nil {
		t.Fatalf("expected stage duration overflow to return error")
	}

	// 3. -disable-compression omits Accept-Encoding: gzip on the wire.
	var gotAE atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAE.Store(r.Header.Get("Accept-Encoding"))
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	prof, err := profile.SingleCall("GET", srv.URL, "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	c, err := newCounterWithOptions(prof, 5*time.Second, time.Second, transportOptions{
		disableCompression: true,
		disableTrace:       true,
	}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.hammer(context.Background())
	if ae, _ := gotAE.Load().(string); ae != "" {
		t.Fatalf("expected empty Accept-Encoding with disableCompression=true, got %q", ae)
	}
}

// TestPBT_AdaptiveProbeConvergence is a model-based PBT verifying that
// runAdaptiveSearch (exponential doubling + binary search) ALWAYS converges
// within `precision` of any monotonic threshold `trueLimit` in O(log N) steps.
func TestPBT_AdaptiveProbeConvergence(t *testing.T) {
	rng := rand.New(rand.NewPCG(20261208, 4242))

	for iter := 0; iter < 500; iter++ {
		startRPS := 1 + rng.IntN(100)
		maxRPS := startRPS + rng.IntN(50000)
		precision := 1 + rng.IntN(200)
		// trueLimit ranges from below startRPS (0) up to above maxRPS.
		trueLimit := rng.IntN(maxRPS + 500)

		steps := 0
		maxSafe, breaking, err := runAdaptiveSearch(startRPS, maxRPS, precision, func(rps int) (bool, error) {
			steps++
			return rps <= trueLimit, nil
		}, nil)
		if err != nil {
			t.Fatalf("iter %d unexpected err: %v", iter, err)
		}

		switch {
		case trueLimit < startRPS:
			if maxSafe != 0 || breaking != startRPS || steps != 1 {
				t.Fatalf("iter %d (start=%d max=%d lim=%d): got safe=%d break=%d steps=%d",
					iter, startRPS, maxRPS, trueLimit, maxSafe, breaking, steps)
			}
		case trueLimit >= maxRPS:
			if maxSafe != maxRPS || breaking != 0 {
				t.Fatalf("iter %d (start=%d max=%d lim=%d): expected full pass, got safe=%d break=%d",
					iter, startRPS, maxRPS, trueLimit, maxSafe, breaking)
			}
		default:
			if !(maxSafe <= trueLimit && trueLimit < breaking) {
				t.Fatalf("iter %d (start=%d max=%d prec=%d lim=%d): bracket violated safe=%d break=%d",
					iter, startRPS, maxRPS, precision, trueLimit, maxSafe, breaking)
			}
			if breaking-maxSafe > precision {
				t.Fatalf("iter %d (start=%d max=%d prec=%d lim=%d): gap %d > precision %d (safe=%d break=%d)",
					iter, startRPS, maxRPS, precision, trueLimit, breaking-maxSafe, precision, maxSafe, breaking)
			}
		}

		// Exact O(log N) step bound: doubling takes <= ceil(log2(max/start))+2,
		// binary search takes <= ceil(log2(max/precision))+2.
		maxDoubling := int(math.Ceil(math.Log2(float64(maxRPS)/float64(startRPS)+1))) + 2
		maxBinary := int(math.Ceil(math.Log2(float64(maxRPS)/float64(precision)+1))) + 2
		maxSteps := maxDoubling + maxBinary
		if steps > maxSteps {
			t.Fatalf("iter %d (start=%d max=%d prec=%d): took %d steps > O(log N) bound %d",
				iter, startRPS, maxRPS, precision, steps, maxSteps)
		}
	}
}

// TestPBT_LiveStatsAndMetricsConsistency scrapes /stats (text + JSON) and
// /metrics (Prometheus) concurrently with active load workers under -race.
func TestPBT_LiveStatsAndMetricsConsistency(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	prof, err := profile.SingleCall("GET", srv.URL, "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	c, err := newCounter(prof, 5*time.Second, time.Second, "", false, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.quiet = true

	start := time.Now()
	statsH := statsHandler(c, func() time.Time { return start }, 100, "live-pbt")
	metricsH := metricsHandler(c)

	ctx, cancel := context.WithCancel(context.Background())
	wp := newWorkerPool(4, func(rec bool) { c.hammerRequest(ctx, rec) })

	var scraperWg sync.WaitGroup
	stopScrapers := make(chan struct{})
	scraperWg.Add(1)
	go func() {
		defer scraperWg.Done()
		for {
			select {
			case <-stopScrapers:
				return
			default:
				// Scrape /stats?format=json
				rec := httptest.NewRecorder()
				statsH(rec, httptest.NewRequest("GET", "/stats?format=json", nil))
				var rep JSONReport
				if err := json.Unmarshal(rec.Body.Bytes(), &rep); err != nil {
					t.Errorf("live /stats?format=json invalid JSON: %v", err)
					return
				}
				if rep.ErrorRate < 0 || rep.ErrorRate > 1 || math.IsNaN(rep.ErrorRate) {
					t.Errorf("live /stats invalid ErrorRate: %v", rep.ErrorRate)
					return
				}
				// Scrape /metrics
				mrec := httptest.NewRecorder()
				metricsH(mrec, httptest.NewRequest("GET", "/metrics", nil))
				body := mrec.Body.String()
				if !strings.Contains(body, "hammer_requests_sent_total") || strings.Contains(body, "NaN") || strings.Contains(body, "Inf") {
					t.Errorf("live /metrics invalid payload:\n%s", body)
					return
				}
			}
		}
	}()

	for i := 0; i < 60; i++ {
		wp.Submit(ctx, true)
	}
	wp.WaitTasks()
	close(stopScrapers)
	scraperWg.Wait()
	wp.Close()
	cancel()
}

// TestGuardrail_HotPathAllocations locks in zero-allocation invariants on our
// performance-critical hot paths so future changes cannot silently regress them.
func TestGuardrail_HotPathAllocations(t *testing.T) {
	// 1. Spilled lock-free histogram Record must allocate 0 objects.
	tr := hist.New()
	for i := 0; i < 17000; i++ {
		tr.Record(float64(i%100) + 0.5)
	}
	if allocs := testing.AllocsPerRun(500, func() {
		tr.Record(12.34)
	}); allocs != 0 {
		t.Fatalf("hist.Tracker.Record (spilled) allocs=%.1f, want 0", allocs)
	}

	// 2. Single-call Profile.NextCall and static RenderRequest must allocate 0 objects.
	prof, err := profile.SingleCall("GET", "https://example.com/health", "", "", map[string]string{"X-Test": "1"})
	if err != nil {
		t.Fatal(err)
	}
	if allocs := testing.AllocsPerRun(500, func() {
		c := prof.NextCall()
		_, _, _, _ = c.RenderRequest(nil)
	}); allocs != 0 {
		t.Fatalf("static NextCall+RenderRequest allocs=%.1f, want 0", allocs)
	}

	// 3. workerPool.Submit on an already-warmed worker must allocate 0 objects.
	wp := newWorkerPool(2, func(bool) {})
	defer wp.Close()
	ctx := context.Background()
	wp.Submit(ctx, true)
	wp.WaitTasks()
	if allocs := testing.AllocsPerRun(200, func() {
		wp.Submit(ctx, true)
		wp.WaitTasks()
	}); allocs != 0 {
		t.Fatalf("workerPool.Submit allocs=%.1f, want 0", allocs)
	}

	// 4. Fast compiled templates (URL + Body + Header) must stay at <= 5 allocs/op
	//    (down from 30 allocs/op with reflection-based text/template).
	tmplProf, err := profile.SingleCall("POST",
		"https://example.com/items/{{ randInt 1000 }}?seq={{ seq }}",
		`{"id":"{{ uuid }}","tag":"{{ randString 12 }}"}`,
		"REST",
		map[string]string{"X-Trace-Id": "{{ uuid }}"},
	)
	if err != nil {
		t.Fatal(err)
	}
	tmplCall := tmplProf.NextCall()
	// Warm pool once.
	_, _, _, _ = tmplCall.RenderRequest(nil)
	if allocs := testing.AllocsPerRun(200, func() {
		_, _, _, _ = tmplCall.RenderRequest(nil)
	}); allocs > 5 {
		t.Fatalf("templated RenderRequest allocs=%.1f, want <= 5", allocs)
	}
}

// TestPBT_CompiledAssertionsEquivalence verifies that buildCompiledAssertions +
// checkExpectJSONCompiled produces identical pass/fail decisions and error
// messages as checkExpectJSONBytes, and tests zero-start buildJSONReport safety
// and visual alignment of renderLatencyHistogram.
func TestPBT_CompiledAssertionsEquivalence(t *testing.T) {
	rng := rand.New(rand.NewPCG(13579, 24680))
	bodies := [][]byte{
		[]byte(`{"code":0,"data":{"id":42,"items":[{"name":"a"},{"name":"b"}]}}`),
		[]byte(`{"code":1,"data":{"id":42}}`),
		[]byte(`{"code":0}`),
		[]byte(`not-json`),
	}
	expectSets := []map[string]string{
		{"code": "0", "data.id": "42", "data.items.1.name": "b"},
		{"code": "0", "data.missing": "x"},
		{"data.items.0.name": "a", "code": "0"},
		{"code": "999"},
	}

	for iter := 0; iter < 100; iter++ {
		body := bodies[rng.IntN(len(bodies))]
		exp := expectSets[rng.IntN(len(expectSets))]
		call := &profile.Call{ExpectJSON: exp}
		ca := buildCompiledAssertions(call)
		if ca == nil || len(ca.expectJSON) != len(exp) {
			t.Fatalf("iter %d invalid compiledAssertions: %+v", iter, ca)
		}
		errCompiled := checkExpectJSONCompiled(body, ca.expectJSON)
		errPlain := checkExpectJSONBytes(body, exp)
		if (errCompiled == nil) != (errPlain == nil) {
			t.Fatalf("iter %d pass/fail mismatch: compiled=%v plain=%v", iter, errCompiled, errPlain)
		}
		if errCompiled != nil && errCompiled.Error() != errPlain.Error() {
			t.Fatalf("iter %d error text mismatch:\n  compiled=%q\n  plain   =%q", iter, errCompiled.Error(), errPlain.Error())
		}
	}

	// Zero start time must never overflow DurationSec to ~292 years.
	prof, err := profile.SingleCall("GET", "http://example.com/health", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	c, err := newCounter(prof, time.Second, time.Second, "", false, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	rep := c.buildJSONReport(time.Time{}, time.Now(), 10, "zero-start")
	if rep.DurationSec != 0 || rep.AchievedRPS != 0 {
		t.Fatalf("zero-start buildJSONReport overflowed: dur=%v rps=%v", rep.DurationSec, rep.AchievedRPS)
	}

	// Histogram rows must align counts cleanly even with multi-byte █ and ANSI colors.
	origColor := colorOut
	colorOut = true
	t.Cleanup(func() { colorOut = origColor })
	var hb bytes.Buffer
	renderLatencyHistogram(&hb, []hist.Bin{
		{LowMs: 1, HighMs: 2, Count: 100},
		{LowMs: 2, HighMs: 3, Count: 50},
		{LowMs: 3, HighMs: 4, Count: 1},
		{LowMs: 4, HighMs: 5, Count: 0},
	})
	stripANSI := func(s string) string {
		var out strings.Builder
		for i := 0; i < len(s); i++ {
			if s[i] == '\x1b' && i+1 < len(s) && s[i+1] == '[' {
				for i < len(s) && s[i] != 'm' {
					i++
				}
				continue
			}
			out.WriteByte(s[i])
		}
		return out.String()
	}
	var countCols []int
	for _, line := range strings.Split(strings.TrimSpace(hb.String()), "\n") {
		plain := stripANSI(line)
		if !strings.Contains(plain, " ms  ") {
			continue
		}
		// Find visual rune column where the trailing count starts (after bar + padding).
		idx := strings.LastIndexByte(plain, ' ')
		if idx < 0 {
			t.Fatalf("unexpected histogram row: %q", plain)
		}
		countCols = append(countCols, utf8.RuneCountInString(plain[:idx]))
	}
	if len(countCols) != 4 {
		t.Fatalf("expected 4 histogram rows, got %d:\n%s", len(countCols), hb.String())
	}
	for i := 1; i < len(countCols); i++ {
		if countCols[i] != countCols[0] {
			t.Fatalf("histogram count column misaligned: row 0 col=%d, row %d col=%d\n%s",
				countCols[0], i, countCols[i], hb.String())
		}
	}
}
