package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/chenchaoyi/hammer/profile"
)

// headerFlag collects repeatable -header "Key: Value" flags, preserving order
// and allowing repeated header names (e.g. multiple X-Tag or Cookie headers).
type headerFlag struct {
	list []profile.HeaderKV
}

func (h *headerFlag) String() string { return "" }

func (h *headerFlag) Set(v string) error {
	k, val, ok := strings.Cut(v, ":")
	if !ok {
		return fmt.Errorf("header must be in 'Key: Value' form, got %q", v)
	}
	k = strings.TrimSpace(k)
	if k == "" {
		return fmt.Errorf("header has empty name: %q", v)
	}
	h.list = append(h.list, profile.HeaderKV{Key: k, Value: strings.TrimSpace(val)})
	return nil
}

func (h *headerFlag) List() []profile.HeaderKV {
	if h == nil {
		return nil
	}
	return h.list
}

// kvFlag collects repeatable "key=value" flags (e.g. -expect-json 'code=0').
type kvFlag struct {
	vals map[string]string
}

func (k *kvFlag) String() string { return "" }

func (k *kvFlag) Set(v string) error {
	path, want, ok := strings.Cut(v, "=")
	if !ok {
		return fmt.Errorf("expected 'path=value' form, got %q", v)
	}
	path = strings.TrimSpace(path)
	if path == "" {
		return fmt.Errorf("empty JSON field path in %q", v)
	}
	if k.vals == nil {
		k.vals = make(map[string]string)
	}
	k.vals[path] = want
	return nil
}

func (k *kvFlag) Map() map[string]string {
	if k == nil {
		return nil
	}
	return k.vals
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
	exitChecks = 1 // run completed but one or more SLO/regression checks failed
	exitUsage  = 2 // bad flags / arguments
	exitSetup  = 3 // could not load the profile, build the client, or write output
)

func usage() {
	out := flag.CommandLine.Output()
	fmt.Fprintf(out, `hammer %s — lightweight, agent-friendly HTTP(S) load generator

Usage:
  hammer -url URL [options]                         # zero-config single URL
  hammer -profile FILE [options]                    # weighted mix from file (or "-" for stdin)
  hammer probe [options]                            # find max safe RPS within SLOs
  hammer compare [options] BASE.json CURR.json      # diff two JSON reports / gate regressions
  hammer from-curl [-format profile|cmd]            # convert a curl command to hammer profile/CLI
  hammer selftest [-output json]                    # smoke-test binary (no external target)
  hammer update [options]                           # self-update to latest release
  hammer completion <bash|zsh|fish>                 # generate shell completions
  hammer version                                    # print version

Exit codes: 0 ok · 1 SLO/regression violated · 2 usage error · 3 setup/IO error

Target & Payload:
  -url string                   Single target URL (templating supported)
  -profile string               Profile JSON file path, or "-" to read from stdin
  -method string                HTTP method for -url mode (default "GET")
  -body string                  Request body for -url mode (@path reads from file, @@ escapes @)
  -content-type string          Content-Type for -url mode: REST, WWW, or raw value
  -header 'Key: Value'          HTTP header (repeatable, multi-value, templating & Host supported;
                                merged as default headers in -profile mode)
  -data string                  CSV file with header row for {{ data "col" }} templates

Load & Shaping:
  -rps int                      Target requests per second (default 100)
  -duration duration            Total measurement duration (0 = until -requests or Ctrl+C)
  -requests, -n int             Stop after dispatching N measured requests (0 = unlimited)
  -warmup duration              Unrecorded warmup traffic before measuring metrics & SLOs
  -ramp-up duration             Linearly ramp RPS up to -rps over this duration
  -stages string                Staged RPS schedule, e.g. "20:10s,50:20s,100:20s"
  -drain duration               Graceful drain timeout for in-flight requests at shutdown
  -max-concurrency int          Cap in-flight requests (0 = unlimited)
  -timeout duration             Per-request HTTP timeout (default 30s)

Protocol & Security:
  -proxy string                 HTTP proxy URL (e.g. http://127.0.0.1:8888)
  -insecure                     Skip TLS certificate verification
  -http1                        Force HTTP/1.1 (disable HTTP/2)
  -disable-keepalive            Disable HTTP keep-alive connection reuse
  -disable-compression          Disable automatic gzip Accept-Encoding & decompression
  -no-trace                     Disable per-request httptrace timing hooks for peak RPS
  -no-redirect                  Do not follow HTTP 3xx redirects
  -cert, -key, -cacert string   Client mTLS cert/key PEM and custom CA PEM files

Assertions & SLOs (drive exit code 1 on failure):
  -ok string                    Extra status codes treated as success (e.g. "404,409")
  -expect-body-contains string  Fail request if response body lacks this substring
  -expect-body-not-contains str Fail request if response body contains this substring
  -expect-json 'path=value'     Fail request unless JSON field equals value (repeatable)
  -max-error-rate float         Fail if error rate > fraction [0,1] (-1 disables, default -1)
  -max-p50, -max-p95, -max-p99  Fail if latency percentile exceeds duration (e.g. 250ms)

Output & Diagnostics:
  -output string                Report format: text or json (stdout; logs stay on stderr)
  -json                         Emit JSON report to stdout (alias for -output json)
  -json-out string              Also write structured JSON report to this file
  -dry-run                      Validate profile & preview rendered requests without sending traffic
  -stats-addr string            Serve live /stats (text or ?format=json) & /metrics (Prometheus)
  -slow duration                Slow response threshold (default 1s)
  -quiet                        Suppress live per-second progress monitor and info logs
  -debug                        Verbose per-request logging
  -version                      Print version and exit

Examples:
  hammer -url https://api.example.com/health -rps 50 -duration 10s
  hammer -url https://api.example.com/health -warmup 3s -n 500 -rps 100 -drain 5s
  hammer -url https://api.example.com/items -method POST -body @payload.json -content-type REST
  hammer -url https://api.example.com/ -stages "20:10s,50:20s,100:20s" -output json -quiet \
         -max-error-rate 0.01 -max-p99 500ms | jq .checks
  hammer probe -url https://api.example.com/health -start-rps 20 -step-rps 20 -max-p99 200ms
  hammer compare -max-p99-regression 15%% baseline.json current.json
`, version)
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
		case "probe":
			os.Exit(runProbe(os.Args[2:]))
		case "from-curl":
			os.Exit(runFromCurl(os.Args[2:]))
		case "completion":
			os.Exit(runCompletion(os.Args[2:]))
		case "version":
			fmt.Printf("hammer %s\n", version)
			os.Exit(exitOK)
		case "help":
			os.Exit(runHelp(os.Args[2:]))
		}
	}
	os.Exit(run())
}

func runHelp(args []string) int {
	if len(args) == 0 {
		flag.CommandLine.SetOutput(os.Stdout)
		usage()
		return exitOK
	}
	if len(args) > 1 {
		fmt.Fprintf(os.Stderr, "Error: unexpected argument %q for help\n", args[1])
		return exitUsage
	}
	switch args[0] {
	case "help", "-h", "--help":
		flag.CommandLine.SetOutput(os.Stdout)
		usage()
		return exitOK
	case "probe":
		return runProbe([]string{"-h"})
	case "compare":
		return runCompare([]string{"-h"})
	case "from-curl":
		return runFromCurl([]string{"-h"})
	case "selftest":
		return runSelftest([]string{"-h"})
	case "update":
		return runUpdate([]string{"-h"})
	case "completion":
		return runCompletion([]string{"-h"})
	case "version":
		fmt.Fprintln(os.Stdout, "hammer version — print the hammer version and exit")
		return exitOK
	default:
		fmt.Fprintf(os.Stderr, "Error: unknown help topic %q\nRun 'hammer help' for available commands.\n", args[0])
		return exitUsage
	}
}

// DryRunSample represents one rendered request preview produced by -dry-run.
type DryRunSample struct {
	Name      string             `json:"name,omitempty"`
	Weight    float32            `json:"weight"`
	WeightPct float64            `json:"weight_pct"`
	Method    string             `json:"method"`
	URL       string             `json:"url"`
	Headers   []profile.HeaderKV `json:"headers,omitempty"`
	Body      string             `json:"body,omitempty"`
}

func runDryRun(w io.Writer, prof *profile.Profile, profileLabel, output string) int {
	totalWeight := float64(prof.TotalWeight())
	calls := prof.Calls()
	samples := make([]DryRunSample, 0, len(calls))
	for _, call := range calls {
		row := prof.NextDataRow()
		u, body, hdrs, err := call.RenderRequest(row)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: render template for %s %s: %v\n", call.Method, call.URL, err)
			return exitSetup
		}
		if req, rerr := http.NewRequest(call.Method, u, nil); rerr != nil {
			fmt.Fprintf(os.Stderr, "Error: invalid rendered request %s %s: %v\n", call.Method, u, rerr)
			return exitSetup
		} else if req.URL.Scheme == "" || req.URL.Host == "" {
			fmt.Fprintf(os.Stderr, "Error: invalid rendered URL %q (must include scheme and host)\n", u)
			return exitSetup
		}
		effHeaders := make([]profile.HeaderKV, 0, len(hdrs)+2)
		hasUA := false
		hasCT := false
		for _, kv := range hdrs {
			if strings.EqualFold(kv.Key, "User-Agent") {
				hasUA = true
			}
			if strings.EqualFold(kv.Key, "Content-Type") {
				hasCT = true
			}
		}
		if !hasUA {
			effHeaders = append(effHeaders, profile.HeaderKV{Key: "User-Agent", Value: "hammer/" + version})
		}
		if !hasCT && (call.Method == "PATCH" || call.Method == "PUT" || call.Method == "POST" || body != "") {
			switch call.Type {
			case "REST":
				effHeaders = append(effHeaders, profile.HeaderKV{Key: "Content-Type", Value: "application/json; charset=utf-8"})
			case "WWW":
				effHeaders = append(effHeaders, profile.HeaderKV{Key: "Content-Type", Value: "application/x-www-form-urlencoded"})
			case "":
			default:
				effHeaders = append(effHeaders, profile.HeaderKV{Key: "Content-Type", Value: call.Type})
			}
		}
		effHeaders = append(effHeaders, hdrs...)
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
		for _, kv := range s.Headers {
			fmt.Fprintf(w, "  %s: %s\n", po(kv.Key, cDim), kv.Value)
		}
		if s.Body != "" {
			fmt.Fprintf(w, "  %s %s\n", po("Body:", cDim), s.Body)
		}
	}
	return exitOK
}

func run() int {
	var (
		rps                int
		profileFile        string
		targetURL          string
		method             string
		bodyRaw            string
		contentType        string
		dataFile           string
		expectContains     string
		expectNot          string
		duration           time.Duration
		warmup             time.Duration
		rampUp             time.Duration
		stagesRaw          string
		drain              time.Duration
		maxRequests        int64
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
		dryRun             bool
		maxConcurrency     int
		debug              bool
		quiet              bool
		output             string
		asJSON             bool
		statsAddr          string
		extraOKList        string
		jsonOut            string
		showVersion        bool
		maxErrorRate       float64
		maxP50             time.Duration
		maxP95             time.Duration
		maxP99             time.Duration
	)
	headers := &headerFlag{}
	expectJSON := &kvFlag{}

	flag.Usage = usage
	flag.IntVar(&rps, "rps", 100, "target requests per second")
	flag.StringVar(&profileFile, "profile", "", "path to a traffic profile JSON file, or \"-\" to read from stdin")
	flag.StringVar(&targetURL, "url", "", "single target URL (zero-config mode; alternative to -profile)")
	flag.StringVar(&method, "method", "GET", "HTTP method for -url mode")
	flag.StringVar(&bodyRaw, "body", "", "request body for -url mode (templating supported; prefix @path to read from file)")
	flag.StringVar(&contentType, "content-type", "", "Content-Type for -url mode: REST, WWW, or a raw value")
	flag.Var(headers, "header", "header as 'Key: Value' (repeatable; templating supported; merged as defaults in -profile mode)")
	flag.StringVar(&dataFile, "data", "", "CSV file with header row for {{ data \"col\" }} templates")
	flag.StringVar(&expectContains, "expect-body-contains", "", "fail request if response body does not contain this substring")
	flag.StringVar(&expectNot, "expect-body-not-contains", "", "fail request if response body contains this substring")
	flag.Var(expectJSON, "expect-json", "fail request unless JSON field equals 'path=value' (repeatable)")
	flag.DurationVar(&duration, "duration", 0, "total measurement duration to run; 0 means run until -requests or Ctrl+C")
	flag.DurationVar(&warmup, "warmup", 0, "warmup duration before recording metrics and evaluating SLOs")
	flag.DurationVar(&rampUp, "ramp-up", 0, "linearly ramp RPS up to -rps over this duration")
	flag.StringVar(&stagesRaw, "stages", "", "staged RPS schedule, e.g. \"20:10s,50:20s,100:20s\"")
	flag.DurationVar(&drain, "drain", 0, "graceful drain timeout for in-flight requests after duration/requests completes")
	flag.Int64Var(&maxRequests, "requests", 0, "stop after dispatching this many measured requests; 0 means unlimited")
	flag.Int64Var(&maxRequests, "n", 0, "shorthand for -requests")
	flag.DurationVar(&timeout, "timeout", 30*time.Second, "per-request HTTP timeout")
	flag.DurationVar(&slowThreshold, "slow", time.Second, "log + count responses slower than this threshold")
	flag.StringVar(&proxy, "proxy", "", "HTTP proxy URL (e.g. http://127.0.0.1:8888)")
	flag.BoolVar(&insecureTLS, "insecure", false, "skip TLS certificate verification")
	flag.BoolVar(&http1Only, "http1", false, "force HTTP/1.1 (disable HTTP/2)")
	flag.BoolVar(&disableKA, "disable-keepalive", false, "disable HTTP keep-alive connection reuse")
	flag.BoolVar(&disableCompression, "disable-compression", false, "disable automatic gzip Accept-Encoding & decompression")
	flag.BoolVar(&noTrace, "no-trace", false, "disable per-request httptrace phase timings for peak client RPS")
	flag.BoolVar(&noRedirect, "no-redirect", false, "do not follow HTTP 3xx redirects")
	flag.StringVar(&certFile, "cert", "", "client TLS certificate PEM file (mTLS)")
	flag.StringVar(&keyFile, "key", "", "client TLS private key PEM file (mTLS)")
	flag.StringVar(&caCertFile, "cacert", "", "custom CA certificate PEM file")
	flag.BoolVar(&dryRun, "dry-run", false, "validate profile and preview rendered requests without sending traffic")
	flag.IntVar(&maxConcurrency, "max-concurrency", 0, "cap in-flight requests; 0 means unlimited")
	flag.BoolVar(&debug, "debug", false, "verbose request/response logging")
	flag.BoolVar(&quiet, "quiet", false, "suppress the per-second progress monitor and info logs")
	flag.StringVar(&output, "output", "text", "final report format: text (human) or json (machine-readable, to stdout)")
	flag.BoolVar(&asJSON, "json", false, "emit final report as JSON to stdout (alias for -output json)")
	flag.StringVar(&statsAddr, "stats-addr", "", "address to serve live /stats and /metrics endpoints on (empty disables)")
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
	if asJSON {
		output = "json"
	}
	if rps <= 0 {
		fmt.Fprintln(os.Stderr, "Error: -rps must be positive")
		return exitUsage
	}
	if time.Second/time.Duration(rps) <= 0 {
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
	if rampUp < 0 {
		fmt.Fprintln(os.Stderr, "Error: -ramp-up must be non-negative")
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
	if math.IsNaN(maxErrorRate) || math.IsInf(maxErrorRate, 0) || maxErrorRate > 1 || (maxErrorRate < 0 && maxErrorRate != -1) {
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

	stages, err := parseStages(stagesRaw)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: parse -stages: %v\n", err)
		return exitUsage
	}
	if len(stages) > 0 && rampUp > 0 {
		fmt.Fprintln(os.Stderr, "Error: pass either -stages or -ramp-up, not both")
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

	// --- Load the traffic profile & optional CSV data pool -------------
	var (
		prof         *profile.Profile
		profileLabel string
	)
	switch {
	case targetURL != "":
		prof, err = profile.SingleCallWithHeaderList(method, targetURL, body, contentType, headers.List())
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
	if targetURL == "" && len(headers.List()) > 0 {
		if err := prof.ApplyDefaultHeaderList(headers.List()); err != nil {
			fmt.Fprintf(os.Stderr, "Error: apply -header defaults: %v\n", err)
			return exitSetup
		}
	}
	prof.ApplyDefaultAssertions(expectContains, expectNot)
	prof.ApplyDefaultJSONAssertions(expectJSON.Map())
	if dataFile != "" {
		dp, derr := profile.LoadDataCSV(dataFile)
		if derr != nil {
			fmt.Fprintf(os.Stderr, "Error: load -data %s: %v\n", dataFile, derr)
			return exitSetup
		}
		prof.SetDataPool(dp)
	}

	if dryRun {
		return runDryRun(os.Stdout, prof, profileLabel, output)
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
	c, err := newCounterWithOptions(prof, timeout, slowThreshold, tOpts, debug, extraOK)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: init: %v\n", err)
		return exitSetup
	}
	defer c.Close()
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

	reportRPS := rps
	if len(stages) > 0 {
		reportRPS = stages[len(stages)-1].RPS
	}

	if statsAddr != "" {
		ln, err := net.Listen("tcp", statsAddr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: listen stats server on %s: %v\n", statsAddr, err)
			return exitSetup
		}
		mux := http.NewServeMux()
		mux.HandleFunc("/stats", statsHandler(c, getStartTime, reportRPS, profileLabel))
		mux.HandleFunc("/metrics", metricsHandler(c))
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
			log.Printf("Stats endpoint: http://%s/stats (Prometheus: /metrics)", ln.Addr().String())
		}
	}

	wp := newWorkerPool(maxConcurrency, func(record bool) {
		c.hammerRequest(reqCtx, record)
	})
	defer wp.Close()

	makeLauncher := func(loopCtx context.Context, record bool) func() bool {
		return func() bool {
			return wp.Submit(loopCtx, record)
		}
	}

	// --- Optional warmup phase (unrecorded traffic) --------------------
	if warmup > 0 {
		warmRPS := rps
		if len(stages) > 0 {
			warmRPS = stages[0].RPS
		}
		if !quiet {
			log.Printf("Warming up @ %s for %s (target=%s)",
				pe(fmt.Sprintf("%d rps", warmRPS), cOrange, cBold),
				warmup,
				pe(profileLabel, cDim))
		}
		warmCtx, warmCancel := context.WithTimeout(parentCtx, warmup)
		runPacedLoop(warmCtx, rateSchedule{targetRPS: warmRPS}, 0, makeLauncher(warmCtx, false))
		warmCancel()
	}

	// --- Measurement phase ---------------------------------------------
	startMu.Lock()
	startTime = time.Now()
	startMu.Unlock()

	sched := rateSchedule{
		targetRPS: rps,
		rampUp:    rampUp,
		stages:    stages,
	}
	effectiveDur := duration
	if len(stages) > 0 && (effectiveDur == 0 || sched.totalStageDuration() < effectiveDur) {
		effectiveDur = sched.totalStageDuration()
	}
	if effectiveDur > 0 && parentCtx.Err() == nil {
		t := time.AfterFunc(effectiveDur, dispatchCancel)
		defer t.Stop()
	}

	// Run the per-second progress monitor on its own goroutine so a saturated
	// -max-concurrency semaphore never stalls live logging.
	var monWg sync.WaitGroup
	monitorDone := make(chan struct{})
	if !quiet && parentCtx.Err() == nil {
		rateLabel := fmt.Sprintf("%d rps", rps)
		if len(stages) > 0 {
			rateLabel = fmt.Sprintf("staged (%s)", stagesRaw)
		} else if rampUp > 0 {
			rateLabel = fmt.Sprintf("ramp-up -> %d rps over %s", rps, rampUp)
		}
		durLabel := "until interrupted"
		switch {
		case effectiveDur > 0 && maxRequests > 0:
			durLabel = fmt.Sprintf("for %s or %d requests", effectiveDur, maxRequests)
		case effectiveDur > 0:
			durLabel = "for " + effectiveDur.String()
		case maxRequests > 0:
			durLabel = fmt.Sprintf("for %d requests", maxRequests)
		}
		log.Printf("Hammering @ %s %s (timeout=%s, target=%s)",
			pe(rateLabel, cOrange, cBold),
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

	_, stoppedByRequests := runPacedLoop(dispatchCtx, sched, maxRequests, makeLauncher(dispatchCtx, true))

	// --- Shutdown / drain ----------------------------------------------
	waitAll := func() <-chan struct{} {
		ch := make(chan struct{})
		go func() {
			wp.WaitTasks()
			close(ch)
		}()
		return ch
	}

	switch {
	case parentCtx.Err() != nil:
		reqCancel()
		wp.WaitTasks()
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
		allDone := waitAll()
		select {
		case <-allDone:
		case <-parentCtx.Done():
			reqCancel()
			<-allDone
		}
	default:
		reqCancel()
		wp.WaitTasks()
	}

	close(monitorDone)
	monWg.Wait()
	endTime := time.Now()

	if !quiet {
		log.Println(pe("Stopping...", cDim))
	}

	r := c.buildJSONReport(getStartTime(), endTime, reportRPS, profileLabel)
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
