package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/chenchaoyi/hammer/profile"
)

// ProbeStepResult summarizes one RPS step executed by `hammer probe`.
type ProbeStepResult struct {
	TargetRPS   int           `json:"target_rps"`
	AchievedRPS float64       `json:"achieved_rps"`
	Sent        int64         `json:"sent"`
	Received    int64         `json:"received"`
	Errors      int64         `json:"errors"`
	ErrorRate   float64       `json:"error_rate"`
	P50Ms       float64       `json:"p50_ms"`
	P95Ms       float64       `json:"p95_ms"`
	P99Ms       float64       `json:"p99_ms"`
	Passed      bool          `json:"passed"`
	Checks      *ChecksReport `json:"checks,omitempty"`
}

// ProbeReport is the structured output of `hammer probe`.
type ProbeReport struct {
	Mode        string            `json:"mode"`
	Target      string            `json:"target"`
	StartRPS    int               `json:"start_rps"`
	StepRPS     int               `json:"step_rps"`
	MaxRPS      int               `json:"max_rps"`
	StepSec     float64           `json:"step_duration_sec"`
	MaxSafeRPS  int               `json:"max_safe_rps"`
	BreakingRPS int               `json:"breaking_rps,omitempty"`
	Steps       []ProbeStepResult `json:"steps"`
}

func runProbe(args []string) int {
	var (
		profileFile        string
		targetURL          string
		method             string
		bodyRaw            string
		contentType        string
		dataFile           string
		expectContains     string
		expectNot          string
		startRPS           int
		stepRPS            int
		maxRPS             int
		precision          int
		adaptive           bool
		stepDuration       time.Duration
		warmup             time.Duration
		drain              time.Duration
		timeout            time.Duration
		slowThreshold      time.Duration
		proxy              string
		insecureTLS        bool
		http1Only          bool
		disableKA          bool
		disableCompression bool
		noTrace            bool
		noRedirect         bool
		certFile           string
		keyFile            string
		caCertFile         string
		maxConcurrency     int
		extraOKList        string
		output             string
		asJSON             bool
		quiet              bool
		maxErrorRate       float64
		maxP50             time.Duration
		maxP95             time.Duration
		maxP99             time.Duration
	)
	headers := &headerFlag{}
	expectJSON := &kvFlag{}

	fs := flag.NewFlagSet("probe", flag.ContinueOnError)
	fs.StringVar(&profileFile, "profile", "", "path to a traffic profile JSON file, or \"-\" to read from stdin")
	fs.StringVar(&targetURL, "url", "", "single target URL")
	fs.StringVar(&method, "method", "GET", "HTTP method for -url mode")
	fs.StringVar(&bodyRaw, "body", "", "request body for -url mode (@path reads from file)")
	fs.StringVar(&contentType, "content-type", "", "Content-Type for -url mode: REST, WWW, or raw value")
	fs.Var(headers, "header", "header as 'Key: Value' (repeatable)")
	fs.StringVar(&dataFile, "data", "", "CSV data file with header row for {{ data \"col\" }} templates")
	fs.StringVar(&expectContains, "expect-body-contains", "", "fail request if response body does not contain this substring")
	fs.StringVar(&expectNot, "expect-body-not-contains", "", "fail request if response body contains this substring")
	fs.Var(expectJSON, "expect-json", "fail request unless JSON field matches 'path=value' (repeatable)")
	fs.IntVar(&startRPS, "start-rps", 10, "initial RPS for the first probe step")
	fs.IntVar(&stepRPS, "step-rps", 10, "RPS increment (linear mode) or default precision (adaptive mode)")
	fs.IntVar(&maxRPS, "max-rps", 200, "maximum RPS ceiling to stop probing")
	fs.BoolVar(&adaptive, "adaptive", false, "exponentially double RPS until failure, then binary-search the breaking point")
	fs.IntVar(&precision, "precision", 0, "convergence RPS precision for -adaptive mode (defaults to -step-rps)")
	fs.DurationVar(&stepDuration, "step-duration", 10*time.Second, "measurement duration per RPS step")
	fs.DurationVar(&warmup, "warmup", 0, "optional warmup duration at start-rps before step 1")
	fs.DurationVar(&drain, "drain", 2*time.Second, "graceful drain timeout at the end of each step")
	fs.DurationVar(&timeout, "timeout", 30*time.Second, "per-request HTTP timeout")
	fs.DurationVar(&slowThreshold, "slow", time.Second, "slow response threshold")
	fs.StringVar(&proxy, "proxy", "", "HTTP proxy URL")
	fs.BoolVar(&insecureTLS, "insecure", false, "skip TLS certificate verification")
	fs.BoolVar(&http1Only, "http1", false, "force HTTP/1.1 (disable HTTP/2)")
	fs.BoolVar(&disableKA, "disable-keepalive", false, "disable HTTP keep-alive connection reuse")
	fs.BoolVar(&disableCompression, "disable-compression", false, "disable automatic gzip Accept-Encoding & decompression")
	fs.BoolVar(&noTrace, "no-trace", false, "disable per-request httptrace phase timings for peak client RPS")
	fs.BoolVar(&noRedirect, "no-redirect", false, "do not follow HTTP 3xx redirects")
	fs.StringVar(&certFile, "cert", "", "client TLS certificate PEM file (mTLS)")
	fs.StringVar(&keyFile, "key", "", "client TLS private key PEM file (mTLS)")
	fs.StringVar(&caCertFile, "cacert", "", "custom CA certificate PEM file")
	fs.IntVar(&maxConcurrency, "max-concurrency", 0, "cap in-flight requests; 0 means unlimited")
	fs.StringVar(&extraOKList, "ok", "", "extra status codes treated as success (e.g. \"404,409\")")
	fs.StringVar(&output, "output", "text", "output format: text or json")
	fs.BoolVar(&asJSON, "json", false, "emit probe report as JSON to stdout (alias for -output json)")
	fs.BoolVar(&quiet, "quiet", false, "suppress per-step progress logs on stderr")
	fs.Float64Var(&maxErrorRate, "max-error-rate", -1, "SLO max error rate [0,1] (defaults to 0.01 if no SLO flag is given)")
	fs.DurationVar(&maxP50, "max-p50", 0, "SLO max p50 latency")
	fs.DurationVar(&maxP95, "max-p95", 0, "SLO max p95 latency")
	fs.DurationVar(&maxP99, "max-p99", 0, "SLO max p99 latency")

	fs.Usage = func() {
		fmt.Fprint(fs.Output(), `hammer probe — automatically find the maximum safe RPS within your SLOs

Steps RPS upward from -start-rps by -step-rps until an SLO threshold fails or
-max-rps is reached. If no -max-* SLO flag is provided, defaults to
-max-error-rate 0.01 (<= 1% errors).

Usage:
  hammer probe -url URL [options]
  hammer probe -profile FILE [options]

Exit codes: 0 found safe RPS (> 0) · 1 failed at start-rps · 2 usage · 3 setup

Examples:
  hammer probe -url https://api.example.com/health \
               -start-rps 20 -step-rps 20 -max-rps 200 -step-duration 10s \
               -max-p99 250ms -max-error-rate 0.01 -output json

Options:
`)
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return exitOK
		}
		return exitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "Error: unexpected positional argument %q\n", fs.Arg(0))
		return exitUsage
	}
	switch output {
	case "text", "json":
	default:
		fmt.Fprintf(os.Stderr, "Error: -output must be \"text\" or \"json\", got %q\n", output)
		return exitUsage
	}
	wantJSON := asJSON || output == "json"

	if startRPS <= 0 || stepRPS <= 0 || maxRPS < startRPS || precision < 0 {
		fmt.Fprintln(os.Stderr, "Error: require 0 < -start-rps <= -max-rps, -step-rps > 0, and -precision >= 0")
		return exitUsage
	}
	if time.Second/time.Duration(maxRPS) <= 0 {
		fmt.Fprintln(os.Stderr, "Error: -max-rps is too large")
		return exitUsage
	}
	if precision == 0 {
		precision = stepRPS
	}
	if stepDuration <= 0 || warmup < 0 || drain < 0 || timeout <= 0 || slowThreshold < 0 || maxConcurrency < 0 {
		fmt.Fprintln(os.Stderr, "Error: -step-duration and -timeout must be positive; -warmup, -drain, -slow, -max-concurrency non-negative")
		return exitUsage
	}
	if math.IsNaN(maxErrorRate) || math.IsInf(maxErrorRate, 0) || maxErrorRate > 1 || (maxErrorRate < 0 && maxErrorRate != -1) {
		fmt.Fprintln(os.Stderr, "Error: -max-error-rate must be in [0,1] (or -1 to disable)")
		return exitUsage
	}
	if maxP50 < 0 || maxP95 < 0 || maxP99 < 0 {
		fmt.Fprintln(os.Stderr, "Error: -max-p50, -max-p95, and -max-p99 must be non-negative")
		return exitUsage
	}
	if (targetURL == "" && profileFile == "") || (targetURL != "" && profileFile != "") {
		fmt.Fprintln(os.Stderr, "Error: pass exactly one of -url or -profile")
		return exitUsage
	}

	extraOK, err := parseExtraOKCodes(extraOKList)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: parse -ok: %v\n", err)
		return exitUsage
	}
	body, err := resolveBody(bodyRaw)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return exitSetup
	}
	var dataPool *profile.DataPool
	if dataFile != "" {
		dataPool, err = profile.LoadDataCSV(dataFile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: load -data %s: %v\n", dataFile, err)
			return exitSetup
		}
	}

	thr := thresholds{maxErrorRate: maxErrorRate, maxP50: maxP50, maxP95: maxP95, maxP99: maxP99}
	if !thr.configured() {
		thr.maxErrorRate = 0.01
	}

	colorErr = colorEnabled(os.Stderr)
	colorOut = colorEnabled(os.Stdout) && !wantJSON

	buildProfile := func() (*profile.Profile, string, error) {
		var prof *profile.Profile
		var label string
		var lerr error
		switch {
		case targetURL != "":
			prof, lerr = profile.SingleCallWithHeaderList(method, targetURL, body, contentType, headers.List())
			label = targetURL
		case profileFile == "-":
			prof, lerr = profile.LoadFromReader(os.Stdin)
			label = "stdin"
		default:
			prof, lerr = profile.LoadFromFile(profileFile)
			label = profileFile
		}
		if lerr != nil {
			return nil, "", lerr
		}
		if targetURL == "" && len(headers.List()) > 0 {
			if err := prof.ApplyDefaultHeaderList(headers.List()); err != nil {
				return nil, "", err
			}
		}
		prof.ApplyDefaultAssertions(expectContains, expectNot)
		prof.ApplyDefaultJSONAssertions(expectJSON.Map())
		if dataPool != nil {
			prof.SetDataPool(dataPool)
		}
		return prof, label, nil
	}

	// Validate profile & transport upfront before probing.
	initialProf, label, err := buildProfile()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: load profile: %v\n", err)
		return exitSetup
	}
	tOpts := transportOptions{
		proxyURL:           proxy,
		insecureTLS:        insecureTLS,
		http1Only:          http1Only,
		disableKeepAlive:   disableKA,
		disableCompression: disableCompression,
		disableTrace:       noTrace,
		maxConcurrency:     maxConcurrency,
		certFile:           certFile,
		keyFile:            keyFile,
		caCertFile:         caCertFile,
	}
	// Build one shared http.Transport across warmup & all probe steps so idle
	// keep-alive connections are reused across steps and cleaned up once on exit.
	sharedTr, err := buildTransport(tOpts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: init: %v\n", err)
		return exitSetup
	}
	defer sharedTr.CloseIdleConnections()
	tOpts.sharedTransport = sharedTr

	parentCtx, signalCancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer signalCancel()

	// Optional initial warmup at startRPS.
	if warmup > 0 {
		if !quiet {
			log.Printf("Probing warmup @ %s for %s...", pe(fmt.Sprintf("%d rps", startRPS), cOrange, cBold), warmup)
		}
		wc, _ := newCounterWithOptions(initialProf, timeout, slowThreshold, tOpts, false, extraOK)
		if noRedirect {
			wc.disableRedirects()
		}
		wc.quiet = true
		_ = runProbeStep(parentCtx, wc, startRPS, warmup, drain, maxConcurrency, false)
	}

	mode := "linear"
	if adaptive {
		mode = "adaptive"
	}
	rep := &ProbeReport{
		Mode:     mode,
		Target:   label,
		StartRPS: startRPS,
		StepRPS:  stepRPS,
		MaxRPS:   maxRPS,
		StepSec:  stepDuration.Seconds(),
	}

	evalStep := func(curRPS int) (bool, error) {
		stepProf := initialProf
		if profileFile != "-" {
			if p, _, perr := buildProfile(); perr == nil {
				stepProf = p
			}
		}
		c, err := newCounterWithOptions(stepProf, timeout, slowThreshold, tOpts, false, extraOK)
		if err != nil {
			return false, err
		}
		if noRedirect {
			c.disableRedirects()
		}
		c.quiet = true

		if !quiet {
			log.Printf("Probe step: %s for %s", pe(fmt.Sprintf("%d rps", curRPS), cOrange, cBold), stepDuration)
		}
		stepReport := runProbeStep(parentCtx, c, curRPS, stepDuration, drain, maxConcurrency, true)
		checks := thr.evaluate(stepReport)
		passed := checks == nil || checks.Passed

		step := ProbeStepResult{
			TargetRPS:   curRPS,
			AchievedRPS: stepReport.AchievedRPS,
			Sent:        stepReport.Sent,
			Received:    stepReport.Received,
			Errors:      stepReport.Errors,
			ErrorRate:   stepReport.ErrorRate,
			P50Ms:       stepReport.LatencyMs.P50,
			P95Ms:       stepReport.LatencyMs.P95,
			P99Ms:       stepReport.LatencyMs.P99,
			Passed:      passed,
			Checks:      checks,
		}
		rep.Steps = append(rep.Steps, step)

		if !quiet {
			verdict := pe("PASS", cGreen, cBold)
			if !passed {
				verdict = pe("FAIL", cRed, cBold)
			}
			log.Printf("  -> achieved=%.1f rps  err=%.2f%%  p95=%.1fms  p99=%.1fms  %s",
				step.AchievedRPS, step.ErrorRate*100, step.P95Ms, step.P99Ms, verdict)
		}
		return passed, nil
	}

	if adaptive {
		maxSafe, breaking, err := runAdaptiveSearch(startRPS, maxRPS, precision, evalStep, func() bool {
			return parentCtx.Err() != nil
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: init step: %v\n", err)
			return exitSetup
		}
		rep.MaxSafeRPS = maxSafe
		rep.BreakingRPS = breaking
	} else {
		for curRPS := startRPS; curRPS <= maxRPS && parentCtx.Err() == nil; curRPS += stepRPS {
			passed, err := evalStep(curRPS)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error: init step: %v\n", err)
				return exitSetup
			}
			if passed {
				rep.MaxSafeRPS = curRPS
			} else {
				rep.BreakingRPS = curRPS
				break
			}
		}
	}

	if wantJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			fmt.Fprintf(os.Stderr, "Error: encode probe report: %v\n", err)
			return exitSetup
		}
	} else {
		renderProbeText(os.Stdout, rep)
	}

	if rep.MaxSafeRPS == 0 {
		return exitChecks
	}
	return exitOK
}

// runAdaptiveSearch performs exponential doubling from startRPS up to maxRPS
// until the first failing RPS, then binary-searches between the last passing
// RPS (low) and first failing RPS (high) until high-low <= precision.
func runAdaptiveSearch(startRPS, maxRPS, precision int, eval func(int) (bool, error), shouldStop func() bool) (maxSafe, breaking int, err error) {
	if precision <= 0 {
		precision = 1
	}
	stopped := func() bool {
		return shouldStop != nil && shouldStop()
	}

	low, high := 0, 0
	for cur := startRPS; cur <= maxRPS && !stopped(); {
		passed, e := eval(cur)
		if e != nil {
			return low, high, e
		}
		if passed {
			low = cur
			if cur == maxRPS {
				break
			}
			next := cur * 2
			if next <= cur || next > maxRPS {
				next = maxRPS
			}
			cur = next
		} else {
			high = cur
			break
		}
	}
	for low > 0 && high-low > precision && !stopped() {
		mid := low + (high-low)/2
		if mid <= low || mid >= high {
			break
		}
		passed, e := eval(mid)
		if e != nil {
			return low, high, e
		}
		if passed {
			low = mid
		} else {
			high = mid
		}
	}
	return low, high, nil
}

func runProbeStep(parentCtx context.Context, c *Counter, rps int, dur, drain time.Duration, maxConc int, record bool) *JSONReport {
	dispatchCtx, dispatchCancel := context.WithTimeout(parentCtx, dur)
	defer dispatchCancel()
	reqCtx, reqCancel := context.WithCancel(parentCtx)
	defer reqCancel()

	wp := newWorkerPool(maxConc, func(rec bool) {
		c.hammerRequest(reqCtx, rec)
	})
	defer wp.Close()

	start := time.Now()
	runPacedLoop(dispatchCtx, rateSchedule{targetRPS: rps}, 0, func() bool {
		return wp.Submit(dispatchCtx, record)
	})

	if parentCtx.Err() != nil || drain <= 0 {
		reqCancel()
		wp.WaitTasks()
	} else {
		done := make(chan struct{})
		go func() {
			wp.WaitTasks()
			close(done)
		}()
		t := time.NewTimer(drain)
		select {
		case <-done:
		case <-t.C:
			reqCancel()
			<-done
		case <-parentCtx.Done():
			reqCancel()
			<-done
		}
		t.Stop()
	}
	end := time.Now()
	return c.buildJSONReport(start, end, rps, "probe")
}

func renderProbeText(w io.Writer, rep *ProbeReport) {
	fmt.Fprintln(w)
	fmt.Fprintf(w, "%s (%s)\n", po("=== Capacity Probe ===", cOrange, cBold), rep.Mode)
	fmt.Fprintf(w, "%s %s\n\n", po("Target:", cDim), rep.Target)
	fmt.Fprintf(w, "  %s %s %s %s %s %s\n",
		po(fmt.Sprintf("%-10s", "TargetRPS"), cDim),
		po(fmt.Sprintf("%10s", "Achieved"), cDim),
		po(fmt.Sprintf("%10s", "ErrRate"), cDim),
		po(fmt.Sprintf("%10s", "p95 (ms)"), cDim),
		po(fmt.Sprintf("%10s", "p99 (ms)"), cDim),
		po(fmt.Sprintf("%8s", "Result"), cDim))
	for _, s := range rep.Steps {
		res := po(fmt.Sprintf("%8s", "PASS"), cGreen)
		if !s.Passed {
			res = po(fmt.Sprintf("%8s", "FAIL"), cRed)
		}
		fmt.Fprintf(w, "  %-10d %10.1f %9.2f%% %10.2f %10.2f %s\n",
			s.TargetRPS, s.AchievedRPS, s.ErrorRate*100, s.P95Ms, s.P99Ms, res)
	}
	fmt.Fprintln(w)
	if rep.MaxSafeRPS > 0 {
		fmt.Fprintf(w, "%s %s", po("Max safe RPS:", cDim), po(fmt.Sprintf("%d rps", rep.MaxSafeRPS), cGreen, cBold))
		if rep.BreakingRPS > 0 {
			fmt.Fprintf(w, "  (broke at %s)", po(fmt.Sprintf("%d rps", rep.BreakingRPS), cRed))
		} else {
			fmt.Fprintf(w, "  (reached -max-rps ceiling without breaking)")
		}
		fmt.Fprintln(w)
	} else {
		fmt.Fprintf(w, "%s %s\n", po("Max safe RPS:", cDim), po("0 (failed at initial -start-rps)", cRed, cBold))
	}
}
