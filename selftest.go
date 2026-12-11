package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chenchaoyi/hammer/profile"
)

// selftestResult is the outcome of one self-test assertion.
type selftestResult struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

// runSelftest drives the real load engine against an in-process HTTP server and
// verifies the request path, request accounting, status classification, SLO
// evaluation, and profile parsing all behave. It needs no network and no
// external target, so an agent (or CI) can smoke-test a freshly installed
// binary with `hammer selftest`. It exits 0 when every check passes, 1
// otherwise.
func runSelftest(args []string) int {
	fs := flag.NewFlagSet("selftest", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "emit the results as JSON to stdout (alias for -output json)")
	output := fs.String("output", "text", "output format: text or json")
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), `hammer selftest — smoke-test this binary with no external target

Spins up an in-process HTTP server and drives the real load engine against it,
verifying request accounting, status classification, SLO checks, templating,
and profile parsing. Exits 0 when every check passes, 1 otherwise.

Usage:
  hammer selftest [-output json | -json]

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
	switch *output {
	case "text", "json":
	default:
		fmt.Fprintf(os.Stderr, "Error: -output must be \"text\" or \"json\", got %q\n", *output)
		return exitUsage
	}
	wantJSON := *asJSON || *output == "json"

	colorOut = colorEnabled(os.Stdout) && !wantJSON

	srv, captured := newSelftestServer()
	defer srv.Close()

	var results []selftestResult
	check := func(name string, ok bool, detail string) {
		results = append(results, selftestResult{Name: name, OK: ok, Detail: detail})
	}

	// 1. Happy path: every 200 is received, nothing is counted as an error,
	//    and a latency sample is recorded per successful response.
	{
		c := mustCounter(srv.URL+"/ok", nil)
		fireN(c, 50)
		r := c.buildJSONReport(time.Time{}, time.Time{}, 0, "selftest")
		c.Close()
		ok := r.Sent == 50 && r.Received == 50 && r.Errors == 0 &&
			r.ErrorRate == 0 && r.LatencyMs.Samples == 50 && statusCount(r, 200) == 50
		check("load: 200 OK accounting", ok,
			fmt.Sprintf("sent=%d received=%d errors=%d rate=%.2f samples=%d code200=%d",
				r.Sent, r.Received, r.Errors, r.ErrorRate, r.LatencyMs.Samples, statusCount(r, 200)))
	}

	// 2. A 5xx response is a failure: counted as an error, never received.
	{
		c := mustCounter(srv.URL+"/status?code=500", nil)
		fireN(c, 20)
		r := c.buildJSONReport(time.Time{}, time.Time{}, 0, "selftest")
		c.Close()
		ok := r.Errors == 20 && r.Received == 0 && r.ErrorRate == 1 && statusCount(r, 500) == 20
		check("errors: 5xx counted as failures", ok,
			fmt.Sprintf("errors=%d received=%d rate=%.2f code500=%d",
				r.Errors, r.Received, r.ErrorRate, statusCount(r, 500)))
	}

	// 3. -ok turns an otherwise-failing status into a success.
	{
		c := mustCounter(srv.URL+"/status?code=404", map[int]bool{404: true})
		fireN(c, 10)
		r := c.buildJSONReport(time.Time{}, time.Time{}, 0, "selftest")
		c.Close()
		ok := r.Received == 10 && r.Errors == 0 && r.ErrorRate == 0 && statusCount(r, 404) == 10
		check("extra-ok: -ok code suppresses error", ok,
			fmt.Sprintf("received=%d errors=%d code404=%d", r.Received, r.Errors, statusCount(r, 404)))
	}

	// 4. SLO evaluation fires both ways on a single run: a tiny p95 limit
	//    fails, a generous one passes.
	{
		c := mustCounter(srv.URL+"/slow", nil)
		fireN(c, 10)
		r := c.buildJSONReport(time.Time{}, time.Time{}, 0, "selftest")
		c.Close()
		strict := thresholds{maxErrorRate: -1, maxP95: time.Millisecond}.evaluate(r)
		loose := thresholds{maxErrorRate: -1, maxP95: 10 * time.Second}.evaluate(r)
		ok := strict != nil && !strict.Passed && loose != nil && loose.Passed
		detail := "checks not evaluated"
		if strict != nil && loose != nil {
			detail = fmt.Sprintf("p95=%.2fms strictPass=%v loosePass=%v",
				r.LatencyMs.P95, strict.Passed, loose.Passed)
		}
		check("slo: p95 threshold pass/fail", ok, detail)
	}

	// 5. Per-call headers and the inferred Content-Type reach the server.
	{
		captured.reset()
		c := mustCounterFull("POST", srv.URL+"/echo", `{"x":1}`, "REST",
			map[string]string{"Authorization": "Bearer selftest"}, nil)
		fireN(c, 3)
		c.Close()
		ok := captured.contentType() == "application/json; charset=utf-8" &&
			captured.auth() == "Bearer selftest" && captured.bodyLen() > 0
		check("request: headers + content-type propagate", ok,
			fmt.Sprintf("ct=%q auth=%q bodyLen=%d",
				captured.contentType(), captured.auth(), captured.bodyLen()))
	}

	// 6. The array and stream profile forms parse to the same set of calls.
	{
		arr, errArr := profile.LoadFromReader(strings.NewReader(
			`[{"weight":1,"method":"GET","url":"http://x/a"},{"weight":1,"method":"GET","url":"http://x/b"}]`))
		stream, errStream := profile.LoadFromReader(strings.NewReader(
			`{"weight":1,"method":"GET","url":"http://x/a"} {"weight":1,"method":"GET","url":"http://x/b"}`))
		ok := errArr == nil && errStream == nil && arr != nil && stream != nil &&
			len(arr.Calls()) == 2 && len(stream.Calls()) == 2
		check("profile: array and stream forms agree", ok,
			fmt.Sprintf("arrErr=%v streamErr=%v", errArr, errStream))
	}

	// 7. URL/body/header templates expand per request and Host header overrides req.Host.
	{
		captured.reset()
		c := mustCounterFull("POST", srv.URL+"/echo?id={{ randInt 10000 }}",
			`{"id":"{{ uuid }}"}`, "application/json",
			map[string]string{
				"X-Trace-Id": "{{ uuid }}",
				"Host":       "selftest.example",
			}, nil)
		fireN(c, 2)
		c.Close()
		ok := !strings.Contains(captured.rawQuery(), "{{") &&
			captured.traceID() != "" && !strings.Contains(captured.traceID(), "{{") &&
			captured.host() == "selftest.example" &&
			captured.contentType() == "application/json"
		check("templates: URL/header expansion + Host override", ok,
			fmt.Sprintf("query=%q trace=%q host=%q ct=%q",
				captured.rawQuery(), captured.traceID(), captured.host(), captured.contentType()))
	}

	// 8. Per-call error/percentile tracking and {{ seq }} expansion work.
	{
		c := mustCounter(srv.URL+"/ok?seq={{ seq }}", nil)
		fireN(c, 5)
		r := c.buildJSONReport(time.Now().Add(-time.Second), time.Now(), 10, "selftest")
		c.Close()
		ok := len(r.PerCall) == 1 && r.PerCall[0].Count == 5 && r.PerCall[0].Errors == 0 &&
			r.PerCall[0].P95Ms >= 0 && r.AchievedRPS > 0
		check("per-call: latency percentiles + seq template", ok,
			fmt.Sprintf("calls=%d count=%d errs=%d p95=%.2fms rps=%.2f",
				len(r.PerCall), r.PerCall[0].Count, r.PerCall[0].Errors, r.PerCall[0].P95Ms, r.AchievedRPS))
	}

	// 9. Structured JSON & substring response assertions pass and fail as expected.
	{
		profPass, _ := profile.SingleCall("POST", srv.URL+"/echo", `{"x":1}`, "REST", nil)
		profPass.ApplyDefaultJSONAssertions(map[string]string{"ok": "true"})
		profPass.ApplyDefaultAssertions(`"ok":true`, `"error"`)
		cPass, _ := newCounter(profPass, 30*time.Second, time.Second, "", false, false, nil)
		cPass.quiet = true
		fireN(cPass, 3)
		rPass := cPass.buildJSONReport(time.Time{}, time.Time{}, 0, "selftest")
		cPass.Close()

		profFail, _ := profile.SingleCall("POST", srv.URL+"/echo", `{"x":1}`, "REST", nil)
		profFail.ApplyDefaultJSONAssertions(map[string]string{"ok": "false"})
		cFail, _ := newCounter(profFail, 30*time.Second, time.Second, "", false, false, nil)
		cFail.quiet = true
		fireN(cFail, 3)
		rFail := cFail.buildJSONReport(time.Time{}, time.Time{}, 0, "selftest")
		cFail.Close()

		ok := rPass.Received == 3 && rPass.Errors == 0 &&
			rFail.Received == 0 && rFail.Errors == 3 && len(rFail.ErrorSamples) > 0
		check("assertions: ExpectJSON & ExpectContains pass/fail", ok,
			fmt.Sprintf("passRecv=%d failErr=%d samples=%d", rPass.Received, rFail.Errors, len(rFail.ErrorSamples)))
	}

	// 10. Worker pool + pooled httptrace keep-alive reuse works concurrently.
	{
		c := mustCounter(srv.URL+"/ok", nil)
		ctx := context.Background()
		wp := newWorkerPool(4, func(rec bool) { c.hammerRequest(ctx, rec) })
		for i := 0; i < 20; i++ {
			wp.Submit(ctx, true)
		}
		wp.WaitTasks()
		wp.Close()
		r := c.buildJSONReport(time.Now().Add(-time.Second), time.Now(), 20, "selftest")
		c.Close()
		reused := int64(0)
		if r.TimingMs != nil {
			reused = r.TimingMs.ReusedConns
		}
		ok := r.Sent == 20 && r.Received == 20 && r.Errors == 0 && r.TimingMs != nil && reused > 0
		check("engine: workerPool + httptrace keep-alive reuse", ok,
			fmt.Sprintf("sent=%d recv=%d reused=%d", r.Sent, r.Received, reused))
	}

	// 11. from-curl parsing and compare regression detection work end-to-end.
	{
		toks, err1 := splitShellWords(`curl -X POST 'https://api.example.com/v1/items' -H 'Authorization: Bearer t' -d '{"a":1}'`)
		parsed, err2 := parseCurlTokens(toks)
		base := &JSONReport{AchievedRPS: 100, LatencyMs: LatencyReport{Samples: 10, P99: 10}}
		curr := &JSONReport{AchievedRPS: 100, LatencyMs: LatencyReport{Samples: 10, P99: 20}}
		comp := buildCompareReport("base.json", "curr.json", base, curr, compareThresholds{
			maxP50RegressionPct: -1, maxP95RegressionPct: -1, maxP99RegressionPct: 15,
			maxRPSDropPct: -1, maxErrorDelta: -1,
		})
		ok := err1 == nil && err2 == nil && parsed != nil && parsed.Call.Method == "POST" &&
			comp.Checks != nil && !comp.Checks.Passed
		check("subcommands: from-curl parse + compare regression gate", ok,
			fmt.Sprintf("curlErr=%v/%v compPassed=%v", err1, err2, comp.Checks != nil && comp.Checks.Passed))
	}

	return reportSelftest(os.Stdout, results, wantJSON)
}

// fireN drives n requests synchronously through the real request path so the
// self-test is deterministic (no rate/timing flakiness).
func fireN(c *Counter, n int) {
	ctx := context.Background()
	for i := 0; i < n; i++ {
		c.hammer(ctx)
	}
}

// mustCounter builds a single-call GET counter for url. It panics only on a
// genuine internal bug (the inputs are static and valid), which surfaces as a
// non-zero exit rather than a silently-passing self-test.
func mustCounter(url string, extraOK map[int]bool) *Counter {
	return mustCounterFull("GET", url, "", "", nil, extraOK)
}

func mustCounterFull(method, url, body, ctype string, headers map[string]string, extraOK map[int]bool) *Counter {
	prof, err := profile.SingleCall(method, url, body, ctype, headers)
	if err != nil {
		panic("selftest: build profile: " + err.Error())
	}
	if extraOK == nil {
		extraOK = map[int]bool{}
	}
	c, err := newCounter(prof, 30*time.Second, time.Second, "", false, false, extraOK)
	if err != nil {
		panic("selftest: build counter: " + err.Error())
	}
	c.quiet = true
	return c
}

// statusCount returns the recorded count for an HTTP status code, or 0.
func statusCount(r *JSONReport, code int) int64 {
	for _, b := range r.StatusCodes {
		if b.Code == code {
			return b.Count
		}
	}
	return 0
}

// capturedReq records what the /echo handler last saw, so the self-test can
// assert headers and body propagate. Guarded by a mutex purely for safety.
type capturedReq struct {
	mu      sync.Mutex
	ct      string
	authHdr string
	trace   string
	hostHdr string
	query   string
	bodyN   int
}

func (c *capturedReq) reset() {
	c.mu.Lock()
	c.ct, c.authHdr, c.trace, c.hostHdr, c.query, c.bodyN = "", "", "", "", "", 0
	c.mu.Unlock()
}

func (c *capturedReq) set(ct, auth, trace, host, query string, n int) {
	c.mu.Lock()
	c.ct, c.authHdr, c.trace, c.hostHdr, c.query, c.bodyN = ct, auth, trace, host, query, n
	c.mu.Unlock()
}

func (c *capturedReq) contentType() string { c.mu.Lock(); defer c.mu.Unlock(); return c.ct }
func (c *capturedReq) auth() string        { c.mu.Lock(); defer c.mu.Unlock(); return c.authHdr }
func (c *capturedReq) traceID() string     { c.mu.Lock(); defer c.mu.Unlock(); return c.trace }
func (c *capturedReq) host() string        { c.mu.Lock(); defer c.mu.Unlock(); return c.hostHdr }
func (c *capturedReq) rawQuery() string    { c.mu.Lock(); defer c.mu.Unlock(); return c.query }
func (c *capturedReq) bodyLen() int        { c.mu.Lock(); defer c.mu.Unlock(); return c.bodyN }

// newSelftestServer returns an in-process server with the handful of endpoints
// the self-test drives, plus the capture sink wired into /echo.
func newSelftestServer() (*httptest.Server, *capturedReq) {
	captured := &capturedReq{}
	mux := http.NewServeMux()
	mux.HandleFunc("/ok", func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "ok")
	})
	mux.HandleFunc("/slow", func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(15 * time.Millisecond)
		io.WriteString(w, "slow")
	})
	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		code := 200
		if v := r.URL.Query().Get("code"); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				code = n
			}
		}
		w.WriteHeader(code)
	})
	mux.HandleFunc("/echo", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		captured.set(
			r.Header.Get("Content-Type"),
			r.Header.Get("Authorization"),
			r.Header.Get("X-Trace-Id"),
			r.Host,
			r.URL.RawQuery,
			len(b),
		)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"ok":true}`)
	})
	return httptest.NewServer(mux), captured
}

// reportSelftest renders the results (text or JSON) and returns the exit code.
func reportSelftest(w io.Writer, results []selftestResult, asJSON bool) int {
	passed := 0
	for _, r := range results {
		if r.OK {
			passed++
		}
	}
	failed := len(results) - passed

	if asJSON {
		out := struct {
			Passed  bool             `json:"passed"`
			Total   int              `json:"total"`
			Failed  int              `json:"failed"`
			Results []selftestResult `json:"results"`
		}{Passed: failed == 0, Total: len(results), Failed: failed, Results: results}
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		_ = enc.Encode(out)
	} else {
		fmt.Fprintln(w, po("hammer selftest", cOrange, cBold))
		fmt.Fprintln(w)
		for _, r := range results {
			label := po("PASS", cGreen)
			if !r.OK {
				label = po("FAIL", cRed)
			}
			fmt.Fprintf(w, "  %s  %s\n", label, r.Name)
			if !r.OK && r.Detail != "" {
				fmt.Fprintf(w, "        %s\n", po(r.Detail, cDim))
			}
		}
		fmt.Fprintln(w)
		summary := fmt.Sprintf("%d passed, %d failed", passed, failed)
		color := cGreen
		if failed > 0 {
			color = cRed
		}
		fmt.Fprintln(w, po(summary, color, cBold))
	}

	if failed > 0 {
		return exitChecks
	}
	return exitOK
}
