package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/chenchaoyi/hammer/profile"
)

// headerFlag collects repeatable -header "Key: Value" flags into a map.
type headerFlag map[string]string

func (h headerFlag) String() string { return "" }

func (h headerFlag) Set(v string) error {
	k, val, ok := strings.Cut(v, ":")
	if !ok {
		return fmt.Errorf("header must be in 'Key: Value' form, got %q", v)
	}
	k = strings.TrimSpace(k)
	if k == "" {
		return fmt.Errorf("header has empty name: %q", v)
	}
	h[k] = strings.TrimSpace(val)
	return nil
}

// resolveBody expands curl-style "@path" values by reading the body from disk.
// A leading "@@" escapes a literal "@" prefix.
func resolveBody(raw string) (string, error) {
	if strings.HasPrefix(raw, "@@") {
		return raw[1:], nil
	}
	if !strings.HasPrefix(raw, "@") {
		return raw, nil
	}
	path := strings.TrimSpace(raw[1:])
	if path == "" {
		return "", fmt.Errorf("-body @ requires a file path")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read -body file %s: %w", path, err)
	}
	return string(data), nil
}

// parseExtraOKCodes parses a comma-separated list of status codes
// (e.g. "404,409") into a set, validating each code is in [100, 599].
func parseExtraOKCodes(s string) (map[int]bool, error) {
	out := map[int]bool{}
	s = strings.TrimSpace(s)
	if s == "" {
		return out, nil
	}
	for _, tok := range strings.Split(s, ",") {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		n, err := strconv.Atoi(tok)
		if err != nil {
			return nil, fmt.Errorf("invalid status code %q", tok)
		}
		if n < 100 || n >= 600 {
			return nil, fmt.Errorf("status code %d out of range [100, 599]", n)
		}
		out[n] = true
	}
	return out, nil
}

// version is overridden via -ldflags="-X main.version=..." in release builds.
var version = "dev"

// Exit codes. Stable and documented so agents can branch on them.
const (
	exitOK     = 0 // run completed; all SLO checks (if any) passed
	exitChecks = 1 // run completed but one or more SLO thresholds were violated
	exitUsage  = 2 // bad flags / arguments
	exitSetup  = 3 // could not load the profile, build the client, or write output
)

func usage() {
	out := flag.CommandLine.Output()
	fmt.Fprintf(out, `hammer %s — lightweight, agent-friendly HTTP load generator

Usage:
  hammer -url URL [options]                         # zero-config: hammer a single URL
  hammer -profile FILE [options]                    # weighted traffic mix from a file
  hammer -profile - [options]                       # read the profile from stdin
  hammer compare [options] BASE.json CURR.json      # diff two JSON reports / check regressions
  hammer update [options]                           # self-update to the latest release
  hammer selftest [-output json]                    # smoke-test this binary (no target needed)
  hammer version                                    # print version and exit

Agent-friendly options:
  -output json    emit the structured report to stdout (logs stay on stderr)
  -quiet          suppress the per-second progress monitor
  -dry-run        validate profile and preview rendered requests without sending traffic
  -max-error-rate, -max-p50, -max-p95, -max-p99   assert SLOs; a violation exits 1

Exit codes: 0 ok · 1 SLO/regression violated · 2 usage error · 3 setup error

Examples:
  hammer -url https://api.example.com/health -rps 50 -duration 10s
  hammer -url https://api.example.com/health -n 200 -rps 50 -warmup 2s
  hammer -url https://api.example.com/users -method POST \
         -header 'Authorization: Bearer t' -body @payload.json -content-type REST
  hammer -url https://api.example.com/ -duration 30s \
         -output json -quiet -max-error-rate 0.01 -max-p99 500ms | jq .checks
  cat profile.json | hammer -profile - -dry-run
  hammer compare -max-p99-regression 15%% baseline.json current.json

Options:
`, version)
	flag.PrintDefaults()
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "update":
			os.Exit(runUpdate(os.Args[2:]))
		case "selftest":
			os.Exit(runSelftest(os.Args[2:]))
		case "compare":
			os.Exit(runCompare(os.Args[2:]))
		case "version":
			fmt.Printf("hammer %s\n", version)
			os.Exit(exitOK)
		case "help":
			flag.CommandLine.SetOutput(os.Stdout)
			usage()
			os.Exit(exitOK)
		}
	}
	os.Exit(run())
}

// DryRunSample represents one rendered request preview produced by -dry-run.
type DryRunSample struct {
	Name      string            `json:"name,omitempty"`
	Weight    float32           `json:"weight"`
	WeightPct float64           `json:"weight_pct"`
	Method    string            `json:"method"`
	URL       string            `json:"url"`
	Headers   map[string]string `json:"headers,omitempty"`
	Body      string            `json:"body,omitempty"`
}

func runDryRun(w io.Writer, prof *profile.Profile, profileLabel, output string) int {
	totalWeight := float64(prof.TotalWeight())
	calls := prof.Calls()
	samples := make([]DryRunSample, 0, len(calls))
	for _, call := range calls {
		u, body, err := call.Render()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: render template for %s %s: %v\n", call.Method, call.URL, err)
			return exitSetup
		}
		hdrs, err := call.RenderHeaders()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: render header template for %s %s: %v\n", call.Method, call.URL, err)
			return exitSetup
		}
		effHeaders := make(map[string]string, len(hdrs)+2)
		effHeaders["User-Agent"] = "hammer/" + version
		if call.Method == "PATCH" || call.Method == "PUT" || call.Method == "POST" || body != "" {
			switch call.Type {
			case "REST":
				effHeaders["Content-Type"] = "application/json; charset=utf-8"
			case "WWW":
				effHeaders["Content-Type"] = "application/x-www-form-urlencoded"
			case "":
			default:
				effHeaders["Content-Type"] = call.Type
			}
		}
		for k, v := range hdrs {
			effHeaders[k] = v
		}
		pct := 0.0
		if totalWeight > 0 {
			pct = (float64(call.Weight) / totalWeight) * 100
		}
		samples = append(samples, DryRunSample{
			Name:      call.Name,
			Weight:    call.Weight,
			WeightPct: pct,
			Method:    call.Method,
			URL:       u,
			Headers:   effHeaders,
			Body:      body,
		})
	}

	if output == "json" {
		out := struct {
			DryRun  bool           `json:"dry_run"`
			Profile string         `json:"profile"`
			Calls   int            `json:"calls"`
			Samples []DryRunSample `json:"samples"`
		}{DryRun: true, Profile: profileLabel, Calls: len(calls), Samples: samples}
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		if err := enc.Encode(out); err != nil {
			fmt.Fprintf(os.Stderr, "Error: encode dry-run preview: %v\n", err)
			return exitSetup
		}
		return exitOK
	}

	fmt.Fprintf(w, "%s %s (%d call(s), no requests sent)\n",
		po("=== Dry Run ===", cOrange, cBold), profileLabel, len(calls))
	for i, s := range samples {
		fmt.Fprintln(w)
		title := fmt.Sprintf("#%d (weight %.4g / %.1f%%)", i+1, s.Weight, s.WeightPct)
		if s.Name != "" {
			title = fmt.Sprintf("#%d %s (weight %.4g / %.1f%%)", i+1, s.Name, s.Weight, s.WeightPct)
		}
		fmt.Fprintln(w, po(title, cYelHi, cBold))
		fmt.Fprintf(w, "  %s %s\n", po(s.Method, cCyan, cBold), s.URL)
		keys := make([]string, 0, len(s.Headers))
		for k := range s.Headers {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(w, "  %s: %s\n", po(k, cDim), s.Headers[k])
		}
		if s.Body != "" {
			fmt.Fprintf(w, "  %s %s\n", po("Body:", cDim), s.Body)
		}
	}
	return exitOK
}

func run() int {
	var (
		rps            int
		profileFile    string
		targetURL      string
		method         string
		bodyRaw        string
		contentType    string
		duration       time.Duration
		warmup         time.Duration
		drain          time.Duration
		maxRequests    int64
		timeout        time.Duration
		slowThreshold  time.Duration
		proxy          string
		insecureTLS    bool
		noRedirect     bool
		dryRun         bool
		maxConcurrency int
		debug          bool
		quiet          bool
		output         string
		statsAddr      string
		extraOKList    string
		jsonOut        string
		showVersion    bool
		maxErrorRate   float64
		maxP50         time.Duration
		maxP95         time.Duration
		maxP99         time.Duration
	)
	headers := headerFlag{}

	flag.Usage = usage
	flag.IntVar(&rps, "rps", 100, "target requests per second")
	flag.StringVar(&profileFile, "profile", "", "path to a traffic profile JSON file, or \"-\" to read from stdin")
	flag.StringVar(&targetURL, "url", "", "single target URL (zero-config mode; alternative to -profile)")
	flag.StringVar(&method, "method", "GET", "HTTP method for -url mode")
	flag.StringVar(&bodyRaw, "body", "", "request body for -url mode (templating supported; prefix @path to read from file)")
	flag.StringVar(&contentType, "content-type", "", "Content-Type for -url mode: REST, WWW, or a raw value")
	flag.Var(headers, "header", "header as 'Key: Value' (repeatable; templating supported; merged as defaults in -profile mode)")
	flag.DurationVar(&duration, "duration", 0, "total measurement duration to run; 0 means run until -requests or Ctrl+C")
	flag.DurationVar(&warmup, "warmup", 0, "warmup duration before recording metrics and evaluating SLOs")
	flag.DurationVar(&drain, "drain", 0, "graceful drain timeout for in-flight requests after duration/requests completes")
	flag.Int64Var(&maxRequests, "requests", 0, "stop after dispatching this many measured requests; 0 means unlimited")
	flag.Int64Var(&maxRequests, "n", 0, "shorthand for -requests")
	flag.DurationVar(&timeout, "timeout", 30*time.Second, "per-request HTTP timeout")
	flag.DurationVar(&slowThreshold, "slow", time.Second, "log + count responses slower than this threshold")
	flag.StringVar(&proxy, "proxy", "", "HTTP proxy URL (e.g. http://127.0.0.1:8888)")
	flag.BoolVar(&insecureTLS, "insecure", false, "skip TLS certificate verification")
	flag.BoolVar(&noRedirect, "no-redirect", false, "do not follow HTTP 3xx redirects")
	flag.BoolVar(&dryRun, "dry-run", false, "validate profile and preview rendered requests without sending traffic")
	flag.IntVar(&maxConcurrency, "max-concurrency", 0, "cap in-flight requests; 0 means unlimited")
	flag.BoolVar(&debug, "debug", false, "verbose request/response logging")
	flag.BoolVar(&quiet, "quiet", false, "suppress the per-second progress monitor and info logs")
	flag.StringVar(&output, "output", "text", "final report format: text (human) or json (machine-readable, to stdout)")
	flag.StringVar(&statsAddr, "stats-addr", "", "address to serve a live /stats endpoint on (empty disables it)")
	flag.StringVar(&extraOKList, "ok", "", "extra status codes treated as success (comma-separated, e.g. \"404,409\")")
	flag.StringVar(&jsonOut, "json-out", "", "also write the structured JSON report to this file path")
	flag.BoolVar(&showVersion, "version", false, "print version and exit")
	flag.Float64Var(&maxErrorRate, "max-error-rate", -1, "fail (exit 1) if the error rate exceeds this fraction [0,1]; -1 disables")
	flag.DurationVar(&maxP50, "max-p50", 0, "fail (exit 1) if p50 latency exceeds this duration; 0 disables")
	flag.DurationVar(&maxP95, "max-p95", 0, "fail (exit 1) if p95 latency exceeds this duration; 0 disables")
	flag.DurationVar(&maxP99, "max-p99", 0, "fail (exit 1) if p99 latency exceeds this duration; 0 disables")
	flag.Parse()

	if showVersion {
		fmt.Printf("hammer %s\n", version)
		return exitOK
	}

	// --- Validate flags ------------------------------------------------
	if flag.NArg() > 0 {
		arg := flag.Arg(0)
		fmt.Fprintf(os.Stderr, "Error: unexpected positional argument %q\n", arg)
		if strings.HasPrefix(arg, "http://") || strings.HasPrefix(arg, "https://") {
			fmt.Fprintf(os.Stderr, "Hint: pass target URLs via -url, e.g.: hammer -url %s\n", arg)
		}
		return exitUsage
	}
	switch output {
	case "text", "json":
	default:
		fmt.Fprintf(os.Stderr, "Error: -output must be \"text\" or \"json\", got %q\n", output)
		return exitUsage
	}
	if rps <= 0 {
		fmt.Fprintln(os.Stderr, "Error: -rps must be positive")
		return exitUsage
	}
	interval := time.Second / time.Duration(rps)
	if interval <= 0 {
		fmt.Fprintln(os.Stderr, "Error: -rps is too large")
		return exitUsage
	}
	if duration < 0 {
		fmt.Fprintln(os.Stderr, "Error: -duration must be non-negative")
		return exitUsage
	}
	if warmup < 0 {
		fmt.Fprintln(os.Stderr, "Error: -warmup must be non-negative")
		return exitUsage
	}
	if drain < 0 {
		fmt.Fprintln(os.Stderr, "Error: -drain must be non-negative")
		return exitUsage
	}
	if maxRequests < 0 {
		fmt.Fprintln(os.Stderr, "Error: -requests must be non-negative")
		return exitUsage
	}
	if timeout <= 0 {
		fmt.Fprintln(os.Stderr, "Error: -timeout must be positive")
		return exitUsage
	}
	if slowThreshold < 0 {
		fmt.Fprintln(os.Stderr, "Error: -slow must be non-negative")
		return exitUsage
	}
	if maxConcurrency < 0 {
		fmt.Fprintln(os.Stderr, "Error: -max-concurrency must be non-negative")
		return exitUsage
	}
	if maxErrorRate > 1 || (maxErrorRate < 0 && maxErrorRate != -1) {
		fmt.Fprintln(os.Stderr, "Error: -max-error-rate must be in [0,1] (or -1 to disable)")
		return exitUsage
	}
	if maxP50 < 0 || maxP95 < 0 || maxP99 < 0 {
		fmt.Fprintln(os.Stderr, "Error: -max-p50, -max-p95, and -max-p99 must be non-negative")
		return exitUsage
	}
	if targetURL != "" && profileFile != "" {
		fmt.Fprintln(os.Stderr, "Error: pass either -url or -profile, not both")
		return exitUsage
	}
	if targetURL == "" && profileFile == "" {
		fmt.Fprintln(os.Stderr, "Error: one of -url or -profile is required")
		flag.Usage()
		return exitUsage
	}

	colorErr = colorEnabled(os.Stderr)
	colorOut = colorEnabled(os.Stdout) && output != "json"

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

	// --- Load the traffic profile --------------------------------------
	var (
		prof         *profile.Profile
		profileLabel string
	)
	switch {
	case targetURL != "":
		prof, err = profile.SingleCall(method, targetURL, body, contentType, headers)
		profileLabel = targetURL
	case profileFile == "-":
		prof, err = profile.LoadFromReader(os.Stdin)
		profileLabel = "stdin"
	default:
		prof, err = profile.LoadFromFile(profileFile)
		profileLabel = profileFile
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: load profile: %v\n", err)
		return exitSetup
	}
	if targetURL == "" && len(headers) > 0 {
		if err := prof.ApplyDefaultHeaders(headers); err != nil {
			fmt.Fprintf(os.Stderr, "Error: apply -header defaults: %v\n", err)
			return exitSetup
		}
	}

	if dryRun {
		return runDryRun(os.Stdout, prof, profileLabel, output)
	}

	c, err := newCounter(prof, timeout, slowThreshold, proxy, insecureTLS, debug, extraOK)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: init: %v\n", err)
		return exitSetup
	}
	if noRedirect {
		c.disableRedirects()
	}
	c.quiet = quiet

	thr := thresholds{maxErrorRate: maxErrorRate, maxP50: maxP50, maxP95: maxP95, maxP99: maxP99}

	parentCtx, signalCancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer signalCancel()

	// Decouple dispatching new requests (dispatchCtx) from canceling in-flight
	// requests (reqCtx) so -drain and -requests can finish in-flight work cleanly.
	dispatchCtx, dispatchCancel := context.WithCancel(parentCtx)
	defer dispatchCancel()
	reqCtx, reqCancel := context.WithCancel(parentCtx)
	defer reqCancel()

	var startMu sync.Mutex
	startTime := time.Now()
	getStartTime := func() time.Time {
		startMu.Lock()
		defer startMu.Unlock()
		return startTime
	}

	if statsAddr != "" {
		ln, err := net.Listen("tcp", statsAddr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: listen stats server on %s: %v\n", statsAddr, err)
			return exitSetup
		}
		mux := http.NewServeMux()
		mux.HandleFunc("/stats", statsHandler(c, getStartTime, rps, profileLabel))
		srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
		go func() {
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("stats server: %v", err)
			}
		}()
		defer func() {
			shutdownCtx, cc := context.WithTimeout(context.Background(), 2*time.Second)
			defer cc()
			_ = srv.Shutdown(shutdownCtx)
		}()
		if !quiet {
			log.Printf("Stats endpoint: http://%s/stats", ln.Addr().String())
		}
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var sem chan struct{}
	if maxConcurrency > 0 {
		sem = make(chan struct{}, maxConcurrency)
	}
	var wg sync.WaitGroup

	launch := func(record bool) bool {
		if sem != nil {
			select {
			case sem <- struct{}{}:
			case <-dispatchCtx.Done():
				return false
			}
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if sem != nil {
				defer func() { <-sem }()
			}
			c.hammerRequest(reqCtx, record)
		}()
		return true
	}

	// --- Optional warmup phase (unrecorded traffic) --------------------
	if warmup > 0 {
		if !quiet {
			log.Printf("Warming up @ %s for %s (target=%s)",
				pe(fmt.Sprintf("%d rps", rps), cOrange, cBold),
				warmup,
				pe(profileLabel, cDim))
		}
		warmTimer := time.NewTimer(warmup)
	WARMUP:
		for {
			select {
			case <-parentCtx.Done():
				warmTimer.Stop()
				break WARMUP
			case <-warmTimer.C:
				break WARMUP
			case <-ticker.C:
				if !launch(false) {
					break WARMUP
				}
			}
		}
		warmTimer.Stop()
	}

	// --- Measurement phase ---------------------------------------------
	startMu.Lock()
	startTime = time.Now()
	startMu.Unlock()

	if duration > 0 && parentCtx.Err() == nil {
		t := time.AfterFunc(duration, dispatchCancel)
		defer t.Stop()
	}

	// Run the per-second progress monitor on its own goroutine so a saturated
	// -max-concurrency semaphore never stalls live logging.
	var monWg sync.WaitGroup
	monitorDone := make(chan struct{})
	if !quiet {
		durLabel := "until interrupted"
		switch {
		case duration > 0 && maxRequests > 0:
			durLabel = fmt.Sprintf("for %s or %d requests", duration, maxRequests)
		case duration > 0:
			durLabel = "for " + duration.String()
		case maxRequests > 0:
			durLabel = fmt.Sprintf("for %d requests", maxRequests)
		}
		log.Printf("Hammering @ %s %s (timeout=%s, target=%s)",
			pe(fmt.Sprintf("%d rps", rps), cOrange, cBold),
			durLabel,
			pe(timeout.String(), cDim),
			pe(profileLabel, cDim))

		monWg.Add(1)
		go func() {
			defer monWg.Done()
			mon := time.NewTicker(time.Second)
			defer mon.Stop()
			for {
				select {
				case <-monitorDone:
					return
				case <-mon.C:
					c.tick()
				}
			}
		}()
	}

	var dispatched int64
	stoppedByRequests := false

LOOP:
	for {
		select {
		case <-dispatchCtx.Done():
			break LOOP
		case <-ticker.C:
			if !launch(true) {
				break LOOP
			}
			if maxRequests > 0 {
				dispatched++
				if dispatched >= maxRequests {
					stoppedByRequests = true
					dispatchCancel()
					break LOOP
				}
			}
		}
	}

	// --- Shutdown / drain ----------------------------------------------
	waitAll := func() <-chan struct{} {
		ch := make(chan struct{})
		go func() {
			wg.Wait()
			close(ch)
		}()
		return ch
	}

	switch {
	case parentCtx.Err() != nil:
		// Interrupted via SIGINT/SIGTERM: cancel immediately.
		reqCancel()
		wg.Wait()
	case drain > 0:
		if !quiet {
			log.Printf("%s", pe(fmt.Sprintf("Draining in-flight requests (up to %s)...", drain), cDim))
		}
		allDone := waitAll()
		drainTimer := time.NewTimer(drain)
		select {
		case <-allDone:
		case <-drainTimer.C:
			reqCancel()
			<-allDone
		case <-parentCtx.Done():
			reqCancel()
			<-allDone
		}
		drainTimer.Stop()
	case stoppedByRequests:
		// Completed -requests target: let the dispatched requests finish naturally
		// (bounded by per-request -timeout and SIGINT).
		allDone := waitAll()
		select {
		case <-allDone:
		case <-parentCtx.Done():
			reqCancel()
			<-allDone
		}
	default:
		// Default -duration stop with no -drain: cancel in-flight requests immediately.
		reqCancel()
		wg.Wait()
	}

	close(monitorDone)
	monWg.Wait()
	endTime := time.Now()

	if !quiet {
		log.Println(pe("Stopping...", cDim))
	}

	// Build the report once; render it as text or JSON, and reuse it for
	// both the optional -json-out file and the SLO checks / exit code.
	r := c.buildJSONReport(getStartTime(), endTime, rps, profileLabel)
	checks := thr.evaluate(r)
	r.Checks = checks

	if output == "json" {
		if err := encodeJSONReport(os.Stdout, r); err != nil {
			fmt.Fprintf(os.Stderr, "Error: encode report: %v\n", err)
			return exitSetup
		}
	} else {
		renderTextReport(os.Stdout, r, c.slowThreshold)
	}

	if jsonOut != "" {
		if err := writeJSONReport(jsonOut, r); err != nil {
			fmt.Fprintf(os.Stderr, "Error: write json report: %v\n", err)
			return exitSetup
		}
		if !quiet {
			log.Printf("JSON report written to %s", jsonOut)
		}
	}

	if checks != nil && !checks.Passed {
		return exitChecks
	}
	return exitOK
}
