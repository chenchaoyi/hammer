package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenchaoyi/hammer/profile"
)

func loadOneCallProfile(t *testing.T, url, method, body, ctype string) *profile.Profile {
	t.Helper()
	path := filepath.Join(t.TempDir(), "profile.json")
	contents := `{"Weight":1,"Method":"` + method + `","URL":"` + url +
		`","Body":` + jsonString(body) + `,"Type":"` + ctype + `"}`
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("write profile: %v", err)
	}
	prof, err := profile.LoadFromFile(path)
	if err != nil {
		t.Fatalf("load profile: %v", err)
	}
	return prof
}

func jsonString(s string) string {
	// Tiny JSON-string escaper sufficient for test bodies.
	out := []byte{'"'}
	for _, r := range s {
		switch r {
		case '\\', '"':
			out = append(out, '\\', byte(r))
		case '\n':
			out = append(out, '\\', 'n')
		default:
			out = append(out, []byte(string(r))...)
		}
	}
	out = append(out, '"')
	return string(out)
}

func newTestCounter(t *testing.T, prof *profile.Profile, timeout, slow time.Duration) *Counter {
	t.Helper()
	c, err := newCounter(prof, timeout, slow, "", false, false, nil)
	if err != nil {
		t.Fatalf("newCounter: %v", err)
	}
	return c
}

func withColorState(t *testing.T, out, err bool) {
	t.Helper()
	prevOut, prevErr := colorOut, colorErr
	colorOut, colorErr = out, err
	t.Cleanup(func() {
		colorOut, colorErr = prevOut, prevErr
	})
}

var ansiRE = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func stripANSI(s string) string {
	return ansiRE.ReplaceAllString(s, "")
}

func populatedReportCounter(t *testing.T) *Counter {
	t.Helper()
	prof, err := profile.SingleCall("GET", "https://example.test/ok", "", "", nil)
	if err != nil {
		t.Fatalf("profile: %v", err)
	}
	prof.Calls()[0].Record(int64(25 * time.Millisecond))
	prof.Calls()[0].Record(int64(35 * time.Millisecond))

	c := newTestCounter(t, prof, time.Second, time.Second)
	c.sentCount.Store(5)
	c.recvCount.Store(3)
	c.errCount.Store(2)
	c.canceledCount.Store(1)
	c.slowCount.Store(1)
	c.statusCounts[200].Store(3)
	c.statusCounts[404].Store(1)
	c.statusCounts[500].Store(1)
	c.netErrCounts[netErrTimeout].Store(1)
	c.latency.RecordAll([]float64{10, 20, 30})
	return c
}

func TestREADMEHeroLogoAtTop(t *testing.T) {
	data, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	want := `<p align="center">
  <img src="assets/hammer-logo.svg" alt="hammer — HTTP load generator" height="88">
</p>
`
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	if !strings.HasPrefix(text, want) {
		t.Fatalf("README.md does not start with logo hero:\n%s", text[:min(len(text), 120)])
	}
}

func TestColorHelpersRespectPlainMode(t *testing.T) {
	if got := paint(false, "plain", cRed, cBold); got != "plain" {
		t.Fatalf("paint disabled = %q, want plain", got)
	}
	if got := paint(true, "hot", cRed, cBold); got != cRed+cBold+"hot"+cReset {
		t.Fatalf("paint enabled = %q", got)
	}
	t.Setenv("NO_COLOR", "1")
	if colorEnabled(os.Stdout) {
		t.Fatal("NO_COLOR should disable stdout color")
	}
}

func TestReportPlainModeMatchesExistingBytes(t *testing.T) {
	withColorState(t, false, false)
	c := populatedReportCounter(t)
	checks := &ChecksReport{
		Passed: false,
		Results: []CheckResult{
			{Name: "error_rate", Actual: 0.02, Limit: 0.01, Unit: "ratio", OK: false},
			{Name: "p99_ms", Actual: 150, Limit: 500, Unit: "ms", OK: true},
		},
	}

	var buf bytes.Buffer
	c.report(&buf, checks)

	want := `
=== Summary ===
Sent:     5
Received: 3
Errors:   2  (40.00%)
Canceled: 1  (in-flight at shutdown)
Slow:     1  (> 1s)

Status codes:
  200: 3
  404: 1
  500: 1

Network errors:
  timeout: 1

Latency (ms):  min=10.00  mean=20.00  p50=20.00  p90=20.00  p95=20.00  p99=20.00  max=30.00

--- Per call ---
API: GET https://example.test/ok
Total Call: 2
Avg RT: 0.0300s  (p50=25.00ms p95=25.00ms p99=25.00ms)
+++++++

=== Checks ===
  error_rate   0.02 > 0.01 ratio  FAIL
  p99_ms       150 <= 500 ms  PASS
RESULT: FAIL
`
	if got := buf.String(); got != want {
		t.Fatalf("plain report changed:\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
}

func TestReportColorModeWrapsOnlyDecorations(t *testing.T) {
	withColorState(t, true, false)
	c := populatedReportCounter(t)
	checks := &ChecksReport{
		Passed: false,
		Results: []CheckResult{
			{Name: "error_rate", Actual: 0.02, Limit: 0.01, Unit: "ratio", OK: false},
			{Name: "p99_ms", Actual: 150, Limit: 500, Unit: "ms", OK: true},
		},
	}

	var buf bytes.Buffer
	c.report(&buf, checks)
	got := buf.String()
	if !strings.Contains(got, cOrange+cBold+"=== Summary ==="+cReset) {
		t.Fatalf("summary header not colorized as expected:\n%q", got)
	}
	for _, want := range []string{
		cGreen + "200" + cReset,
		cYellow + "404" + cReset,
		cRed + "500" + cReset,
		cRed + "timeout: 1" + cReset,
		cRed + "FAIL" + cReset,
		cGreen + "PASS" + cReset,
		"RESULT: " + cRed + cBold + "FAIL" + cReset,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("color report missing %q:\n%s", want, got)
		}
	}
	plain := stripANSI(got)
	if strings.Contains(plain, "\x1b[") {
		t.Fatalf("stripANSI left escapes in:\n%q", got)
	}
}

func TestTickPlainAndColorOutput(t *testing.T) {
	prof, err := profile.SingleCall("GET", "https://example.test/ok", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	c := newTestCounter(t, prof, time.Second, time.Second)
	c.sentCount.Store(12)
	c.recvCount.Store(10)
	c.errCount.Store(1)
	c.slowCount.Store(2)
	c.totalTimeNs.Store(int64(1500 * time.Millisecond))

	var plain bytes.Buffer
	logOutput := logWriter(t, &plain)
	withColorState(t, false, false)
	c.tick()
	logOutput()
	want := " SendPS:   12  ReceivePS:   10  AvgRT: 0.1500s  Pending: 1  Err: 1|9.09%  Slow: 18.18%\n"
	if plain.String() != want {
		t.Fatalf("plain tick = %q, want %q", plain.String(), want)
	}

	c.lastSent, c.lastRecv = 0, 0
	var colored bytes.Buffer
	logOutput = logWriter(t, &colored)
	withColorState(t, false, true)
	c.tick()
	logOutput()
	if stripANSI(colored.String()) != want {
		t.Fatalf("color tick plain bytes changed:\n%q\nwant:\n%q", stripANSI(colored.String()), want)
	}
	if !strings.Contains(colored.String(), cRed+"1|9.09%"+cReset) {
		t.Fatalf("color tick did not color error value red:\n%q", colored.String())
	}
}

func logWriter(t *testing.T, w io.Writer) func() {
	t.Helper()
	prevOut := log.Writer()
	prevFlags := log.Flags()
	log.SetOutput(w)
	log.SetFlags(0)
	return func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	}
}

func TestHammer_successCountsAndRecordsLatency(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	prof := loadOneCallProfile(t, srv.URL+"/x", "GET", "", "")
	c := newTestCounter(t, prof, time.Second, time.Second)
	c.hammer(context.Background())

	if got := c.sentCount.Load(); got != 1 {
		t.Errorf("sent=%d, want 1", got)
	}
	if got := c.recvCount.Load(); got != 1 {
		t.Errorf("recv=%d, want 1", got)
	}
	if got := c.errCount.Load(); got != 0 {
		t.Errorf("err=%d, want 0", got)
	}
	if hits.Load() != 1 {
		t.Errorf("server hits=%d, want 1", hits.Load())
	}
	if c.latency.Count() != 1 {
		t.Errorf("latency samples=%d, want 1", c.latency.Count())
	}
}

func TestHammer_status500CountsAsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	prof := loadOneCallProfile(t, srv.URL, "GET", "", "")
	c := newTestCounter(t, prof, time.Second, time.Second)
	c.hammer(context.Background())

	if got := c.errCount.Load(); got != 1 {
		t.Errorf("err=%d, want 1", got)
	}
	if got := c.recvCount.Load(); got != 0 {
		t.Errorf("recv=%d, want 0", got)
	}
}

// Without -ok, 409 is now an error (the previous hard-coded exception was
// dropped). With -ok 409, it counts as success.
func TestHammer_409IsErrorByDefault(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
	}))
	defer srv.Close()

	prof := loadOneCallProfile(t, srv.URL, "GET", "", "")
	c := newTestCounter(t, prof, time.Second, time.Second)
	c.hammer(context.Background())

	if got := c.errCount.Load(); got != 1 {
		t.Errorf("err=%d, want 1", got)
	}
	if got := c.recvCount.Load(); got != 0 {
		t.Errorf("recv=%d, want 0", got)
	}
	if got := c.statusCounts[409].Load(); got != 1 {
		t.Errorf("statusCounts[409]=%d, want 1", got)
	}
}

func TestHammer_extraOKCodeTreatsStatusAsSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
	}))
	defer srv.Close()

	prof := loadOneCallProfile(t, srv.URL, "GET", "", "")
	c, err := newCounter(prof, time.Second, time.Second, "", false, false, map[int]bool{409: true})
	if err != nil {
		t.Fatalf("newCounter: %v", err)
	}
	c.hammer(context.Background())

	if got := c.errCount.Load(); got != 0 {
		t.Errorf("err=%d, want 0", got)
	}
	if got := c.recvCount.Load(); got != 1 {
		t.Errorf("recv=%d, want 1", got)
	}
}

func TestHammer_statusHistogramBuckets(t *testing.T) {
	codes := []int{200, 204, 301, 404, 500}
	var idx atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		i := int(idx.Add(1)-1) % len(codes)
		w.WriteHeader(codes[i])
	}))
	defer srv.Close()

	prof := loadOneCallProfile(t, srv.URL, "GET", "", "")
	c := newTestCounter(t, prof, time.Second, time.Second)
	for i := 0; i < len(codes); i++ {
		c.hammer(context.Background())
	}
	for _, code := range codes {
		if got := c.statusCounts[code].Load(); got != 1 {
			t.Errorf("statusCounts[%d]=%d, want 1", code, got)
		}
	}
}

func TestHammer_slowResponseCounted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(80 * time.Millisecond)
	}))
	defer srv.Close()

	prof := loadOneCallProfile(t, srv.URL, "GET", "", "")
	c := newTestCounter(t, prof, time.Second, 30*time.Millisecond)
	c.hammer(context.Background())

	if got := c.slowCount.Load(); got != 1 {
		t.Errorf("slow=%d, want 1", got)
	}
}

func TestHammer_clientTimeoutCountsAsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(300 * time.Millisecond)
	}))
	defer srv.Close()

	prof := loadOneCallProfile(t, srv.URL, "GET", "", "")
	c := newTestCounter(t, prof, 40*time.Millisecond, time.Second)
	c.hammer(context.Background())

	if got := c.errCount.Load(); got != 1 {
		t.Errorf("err=%d, want 1 on timeout", got)
	}
	if got := c.netErrCounts[netErrTimeout].Load(); got != 1 {
		t.Errorf("netErrCounts[timeout]=%d, want 1", got)
	}
}

// Distinguishes the "client timeout" bucket from the "canceled" bucket:
// per-request -timeout firing must be a timeout, never a cancel.
func TestHammer_clientTimeoutIsTimeoutNotCanceled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(300 * time.Millisecond)
	}))
	defer srv.Close()

	prof := loadOneCallProfile(t, srv.URL, "GET", "", "")
	c := newTestCounter(t, prof, 30*time.Millisecond, time.Second)
	c.hammer(context.Background())

	if got := c.netErrCounts[netErrTimeout].Load(); got != 1 {
		t.Errorf("netErrCounts[timeout]=%d, want 1", got)
	}
	if got := c.canceledCount.Load(); got != 0 {
		t.Errorf("canceledCount=%d, want 0 (client timeout != run cancel)", got)
	}
}

func TestHammer_contextCancelGoesToCanceledBucket(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()

	prof := loadOneCallProfile(t, srv.URL, "GET", "", "")
	c := newTestCounter(t, prof, time.Second, time.Second)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		c.hammer(ctx)
		close(done)
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	<-done

	if got := c.canceledCount.Load(); got != 1 {
		t.Errorf("canceled=%d, want 1", got)
	}
	if got := c.errCount.Load(); got != 0 {
		t.Errorf("err=%d, want 0 (cancel should not count as an error)", got)
	}
}

func TestHammer_connRefusedClassified(t *testing.T) {
	// Pick a port the kernel will refuse (no listener bound).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()

	prof := loadOneCallProfile(t, "http://"+addr+"/", "GET", "", "")
	c := newTestCounter(t, prof, time.Second, time.Second)
	c.hammer(context.Background())

	if got := c.errCount.Load(); got != 1 {
		t.Errorf("err=%d, want 1", got)
	}
	if got := c.netErrCounts[netErrConn].Load(); got != 1 {
		t.Errorf("netErrCounts[conn]=%d, want 1", got)
	}
}

func TestHammer_setsContentTypeForPOST(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Content-Type")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	prof := loadOneCallProfile(t, srv.URL, "POST", `{"a":1}`, "REST")
	c := newTestCounter(t, prof, time.Second, time.Second)
	c.hammer(context.Background())

	if got != "application/json; charset=utf-8" {
		t.Errorf("Content-Type=%q, want REST mapping", got)
	}
}

func TestHammer_noContentTypeForGET(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Content-Type")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// "REST" must not be applied to GET.
	prof := loadOneCallProfile(t, srv.URL, "GET", "", "REST")
	c := newTestCounter(t, prof, time.Second, time.Second)
	c.hammer(context.Background())

	if got != "" {
		t.Errorf("Content-Type=%q, want empty on GET", got)
	}
}

func TestNewCounter_withProxyConfiguresTransport(t *testing.T) {
	prof := loadOneCallProfile(t, "http://example.com/", "GET", "", "")
	c, err := newCounter(prof, time.Second, time.Second, "http://127.0.0.1:8888", false, false, nil)
	if err != nil {
		t.Fatalf("newCounter: %v", err)
	}
	tr, ok := c.client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("Transport type = %T", c.client.Transport)
	}
	if tr.Proxy == nil {
		t.Error("Transport.Proxy not set")
	}
}

func TestNewCounter_invalidProxy(t *testing.T) {
	prof := loadOneCallProfile(t, "http://example.com/", "GET", "", "")
	_, err := newCounter(prof, time.Second, time.Second, ":bad-proxy", false, false, nil)
	if err == nil {
		t.Fatal("expected error on malformed proxy URL")
	}
}

func TestHammer_perCallHeadersAreSentAndOverrideContentType(t *testing.T) {
	gotHeaders := make(chan http.Header, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Clone is safe to ship across the goroutine boundary.
		gotHeaders <- r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	path := filepath.Join(t.TempDir(), "profile.json")
	contents := `{
		"Weight": 1,
		"Method": "POST",
		"URL": "` + srv.URL + `",
		"Body": "{}",
		"Type": "REST",
		"Headers": {
			"Authorization": "Bearer xyz",
			"X-Trace-Id": "abc",
			"Content-Type": "application/vnd.custom+json"
		}
	}`
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	prof, err := profile.LoadFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	c := newTestCounter(t, prof, time.Second, time.Second)
	c.hammer(context.Background())

	h := <-gotHeaders
	if got := h.Get("Authorization"); got != "Bearer xyz" {
		t.Errorf("Authorization=%q, want %q", got, "Bearer xyz")
	}
	if got := h.Get("X-Trace-Id"); got != "abc" {
		t.Errorf("X-Trace-Id=%q, want %q", got, "abc")
	}
	if got := h.Get("Content-Type"); got != "application/vnd.custom+json" {
		t.Errorf("Content-Type=%q, want per-call header to override REST default", got)
	}
}

func TestHammer_templatedURLIsRenderedPerRequest(t *testing.T) {
	paths := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case paths <- r.URL.RequestURI():
		default:
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	path := filepath.Join(t.TempDir(), "profile.json")
	contents := `{
		"Weight": 1,
		"Method": "GET",
		"URL": "` + srv.URL + `/users/{{ randInt 1000000 }}",
		"Body": ""
	}`
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	prof, err := profile.LoadFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	c := newTestCounter(t, prof, time.Second, time.Second)

	// Fire several requests and verify URLs differ (random IDs).
	for i := 0; i < 4; i++ {
		c.hammer(context.Background())
	}
	close(paths)
	seen := map[string]bool{}
	for p := range paths {
		if !strings.HasPrefix(p, "/users/") {
			t.Errorf("path doesn't have expected prefix: %q", p)
		}
		seen[p] = true
	}
	if len(seen) < 2 {
		t.Errorf("expected multiple distinct paths from {{ randInt }}, got %d (%v)", len(seen), seen)
	}
}

func TestBuildJSONReport_writesValidStructuredFile(t *testing.T) {
	codes := []int{200, 200, 200, 500}
	var idx atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		i := int(idx.Add(1)-1) % len(codes)
		w.WriteHeader(codes[i])
	}))
	defer srv.Close()

	prof := loadOneCallProfile(t, srv.URL, "GET", "", "")
	c := newTestCounter(t, prof, time.Second, time.Second)
	for i := 0; i < len(codes); i++ {
		c.hammer(context.Background())
	}

	start := time.Now().Add(-1 * time.Second)
	end := time.Now()
	r := c.buildJSONReport(start, end, 100, "fake.json")

	out := filepath.Join(t.TempDir(), "report.json")
	if err := writeJSONReport(out, r); err != nil {
		t.Fatalf("writeJSONReport: %v", err)
	}

	// Read back and verify structure round-trips.
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var got JSONReport
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v\ndata=%s", err, data)
	}

	if got.Sent != 4 {
		t.Errorf("Sent=%d, want 4", got.Sent)
	}
	if got.Received != 3 {
		t.Errorf("Received=%d, want 3", got.Received)
	}
	if got.Errors != 1 {
		t.Errorf("Errors=%d, want 1", got.Errors)
	}
	if got.TargetRPS != 100 || got.Profile != "fake.json" {
		t.Errorf("TargetRPS=%d Profile=%q", got.TargetRPS, got.Profile)
	}
	if got.DurationSec <= 0 {
		t.Errorf("DurationSec=%v, want > 0", got.DurationSec)
	}

	// Status codes should include 200:3 and 500:1.
	found200, found500 := false, false
	for _, s := range got.StatusCodes {
		if s.Code == 200 && s.Count == 3 {
			found200 = true
		}
		if s.Code == 500 && s.Count == 1 {
			found500 = true
		}
	}
	if !found200 || !found500 {
		t.Errorf("status buckets missing: %+v", got.StatusCodes)
	}

	if got.LatencyMs.Samples != 3 {
		t.Errorf("LatencyMs.Samples=%d, want 3", got.LatencyMs.Samples)
	}
	if got.LatencyMs.Mean <= 0 {
		t.Errorf("LatencyMs.Mean=%v, want > 0", got.LatencyMs.Mean)
	}

	if len(got.PerCall) != 1 || got.PerCall[0].Count != 3 {
		t.Errorf("PerCall=%+v", got.PerCall)
	}
}

func TestParseExtraOKCodes(t *testing.T) {
	tests := []struct {
		in     string
		want   map[int]bool
		hasErr bool
	}{
		{"", map[int]bool{}, false},
		{"404", map[int]bool{404: true}, false},
		{" 404 , 409 ,422 ", map[int]bool{404: true, 409: true, 422: true}, false},
		{"abc", nil, true},
		{"99", nil, true},
		{"600", nil, true},
	}
	for _, tc := range tests {
		t.Run(tc.in, func(t *testing.T) {
			got, err := parseExtraOKCodes(tc.in)
			if (err != nil) != tc.hasErr {
				t.Fatalf("err=%v, hasErr=%v", err, tc.hasErr)
			}
			if tc.hasErr {
				return
			}
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for k, v := range tc.want {
				if got[k] != v {
					t.Errorf("got[%d]=%v, want %v", k, got[k], v)
				}
			}
		})
	}
}

func TestHeaderFlag(t *testing.T) {
	h := &headerFlag{}
	for _, in := range []string{"Authorization: Bearer t", "X-Trace:abc", "Empty-Val:", "X-Tag: a", "X-Tag: b"} {
		if err := h.Set(in); err != nil {
			t.Fatalf("Set(%q): %v", in, err)
		}
	}
	list := h.List()
	if len(list) != 5 {
		t.Fatalf("len(list) = %d; want 5", len(list))
	}
	if list[0].Key != "Authorization" || list[0].Value != "Bearer t" {
		t.Errorf("list[0] = %+v", list[0])
	}
	if list[2].Key != "Empty-Val" || list[2].Value != "" {
		t.Errorf("list[2] = %+v", list[2])
	}
	if list[3].Value != "a" || list[4].Value != "b" {
		t.Errorf("multi-value headers lost: %+v", list[3:])
	}
	// Malformed inputs are rejected.
	for _, bad := range []string{"no-colon", ": novalue"} {
		if err := (&headerFlag{}).Set(bad); err == nil {
			t.Errorf("Set(%q) should fail", bad)
		}
	}
}

func TestErrorRate(t *testing.T) {
	tests := []struct {
		recv, errs int64
		want       float64
	}{
		{0, 0, 0},
		{100, 0, 0},
		{0, 5, 1},
		{90, 10, 0.1},
	}
	for _, tc := range tests {
		if got := errorRate(tc.recv, tc.errs); got != tc.want {
			t.Errorf("errorRate(%d,%d)=%v, want %v", tc.recv, tc.errs, got, tc.want)
		}
	}
}

func TestThresholds_configured(t *testing.T) {
	if (thresholds{maxErrorRate: -1}).configured() {
		t.Error("all-disabled thresholds should report not configured")
	}
	if !(thresholds{maxErrorRate: 0}).configured() {
		t.Error("max-error-rate 0 should be configured")
	}
	if !(thresholds{maxP99: time.Millisecond}).configured() {
		t.Error("max-p99 should be configured")
	}
}

func TestThresholds_evaluate(t *testing.T) {
	r := &JSONReport{
		ErrorRate: 0.02,
		LatencyMs: LatencyReport{Samples: 100, P50: 10, P95: 80, P99: 150},
	}

	// No thresholds → nil report.
	if got := (thresholds{maxErrorRate: -1}).evaluate(r); got != nil {
		t.Errorf("expected nil checks when unconfigured, got %+v", got)
	}

	// Error rate over the limit, p99 under it → overall FAIL.
	thr := thresholds{maxErrorRate: 0.01, maxP99: 500 * time.Millisecond}
	cr := thr.evaluate(r)
	if cr == nil {
		t.Fatal("expected a checks report")
	}
	if cr.Passed {
		t.Error("expected Passed=false (error rate exceeds limit)")
	}
	if len(cr.Results) != 2 {
		t.Fatalf("results=%d, want 2", len(cr.Results))
	}
	byName := map[string]CheckResult{}
	for _, res := range cr.Results {
		byName[res.Name] = res
	}
	if er := byName["error_rate"]; er.OK || er.Actual != 0.02 || er.Limit != 0.01 {
		t.Errorf("error_rate check = %+v", er)
	}
	if p := byName["p99_ms"]; !p.OK || p.Limit != 500 || p.Actual != 150 {
		t.Errorf("p99_ms check = %+v", p)
	}

	// All within limits → PASS.
	pass := thresholds{maxErrorRate: 0.05, maxP50: 50 * time.Millisecond, maxP95: 100 * time.Millisecond}
	if cr := pass.evaluate(r); cr == nil || !cr.Passed {
		t.Errorf("expected all-pass, got %+v", cr)
	}
}

func TestThresholds_zeroSamplesFailsLatencyChecks(t *testing.T) {
	// 100% errors -> 0 latency samples. A latency SLO must FAIL, not silently pass with 0ms.
	r := &JSONReport{
		Sent:      10,
		Received:  0,
		Errors:    10,
		ErrorRate: 1.0,
		LatencyMs: LatencyReport{Samples: 0},
	}
	cr := (thresholds{maxErrorRate: -1, maxP99: 500 * time.Millisecond}).evaluate(r)
	if cr == nil || cr.Passed {
		t.Fatalf("expected FAIL when Samples == 0, got %+v", cr)
	}
	if len(cr.Results) != 1 || cr.Results[0].OK || cr.Results[0].Reason == "" {
		t.Errorf("unexpected result: %+v", cr.Results)
	}
	var buf bytes.Buffer
	withColorState(t, false, false)
	printChecks(&buf, cr)
	if !strings.Contains(buf.String(), "no successful samples") {
		t.Errorf("printChecks output missing reason:\n%s", buf.String())
	}
}

func TestHammer_hostHeaderAndCustomContentTypeAndDeleteBody(t *testing.T) {
	var gotHost, gotCT, gotTrace string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		gotCT = r.Header.Get("Content-Type")
		gotTrace = r.Header.Get("X-Trace-Id")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	prof, err := profile.SingleCall("DELETE", srv.URL, `<req/>`, "application/xml", map[string]string{
		"Host":       "virtual.example.test",
		"X-Trace-Id": "{{ uuid }}",
	})
	if err != nil {
		t.Fatal(err)
	}
	c := newTestCounter(t, prof, time.Second, time.Second)
	c.hammer(context.Background())

	if gotHost != "virtual.example.test" {
		t.Errorf("Host = %q; want virtual.example.test", gotHost)
	}
	if gotCT != "application/xml" {
		t.Errorf("Content-Type = %q; want application/xml (case preserved)", gotCT)
	}
	if gotTrace == "" || strings.Contains(gotTrace, "{{") {
		t.Errorf("X-Trace-Id template not expanded: %q", gotTrace)
	}
}

func TestHammer_noRedirectReturns3xxDirectly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/dest", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	prof := loadOneCallProfile(t, srv.URL+"/start", "GET", "", "")
	c := newTestCounter(t, prof, time.Second, time.Second)
	c.disableRedirects()
	c.hammer(context.Background())

	if got := c.statusCounts[302].Load(); got != 1 {
		t.Errorf("statusCounts[302] = %d; want 1", got)
	}
	if got := c.statusCounts[200].Load(); got != 0 {
		t.Errorf("statusCounts[200] = %d; want 0 (redirect should not be followed)", got)
	}
}

func TestNewCounter_enablesHTTP2(t *testing.T) {
	prof := loadOneCallProfile(t, "https://example.com/", "GET", "", "")
	c := newTestCounter(t, prof, time.Second, time.Second)
	tr, ok := c.client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("Transport type = %T", c.client.Transport)
	}
	if !tr.ForceAttemptHTTP2 {
		t.Error("ForceAttemptHTTP2 = false; want true")
	}
}

func TestHammer_defaultUserAgentAndOverride(t *testing.T) {
	var gotUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	prof := loadOneCallProfile(t, srv.URL, "GET", "", "")
	c := newTestCounter(t, prof, time.Second, time.Second)
	c.hammer(context.Background())
	if !strings.HasPrefix(gotUA, "hammer/") {
		t.Errorf("default User-Agent = %q; want hammer/...", gotUA)
	}

	prof2, err := profile.SingleCall("GET", srv.URL, "", "", map[string]string{"User-Agent": "custom-agent/1.0"})
	if err != nil {
		t.Fatal(err)
	}
	c2 := newTestCounter(t, prof2, time.Second, time.Second)
	c2.hammer(context.Background())
	if gotUA != "custom-agent/1.0" {
		t.Errorf("overridden User-Agent = %q; want custom-agent/1.0", gotUA)
	}
}

func TestCounter_errorSamplesCappedAndSorted(t *testing.T) {
	prof := loadOneCallProfile(t, "http://example.test/", "GET", "", "")
	c := newTestCounter(t, prof, time.Second, time.Second)

	c.recordErrorSample(netErrConn, "dial tcp: connection refused")
	c.recordErrorSample(netErrConn, "dial tcp: connection refused")
	c.recordErrorSample(netErrTimeout, "context deadline exceeded")
	for i := 0; i < 10; i++ {
		c.recordErrorSample(netErrOther, "extra-"+string(rune('a'+i)))
	}
	samples := c.errorSamplesSnapshot()
	if len(samples) != maxErrorSamples {
		t.Fatalf("len(samples) = %d; want %d", len(samples), maxErrorSamples)
	}
	if samples[0].Category != "conn" || samples[0].Count != 2 {
		t.Errorf("top error sample = %+v; want conn x2", samples[0])
	}

	var buf bytes.Buffer
	withColorState(t, false, false)
	c.report(&buf, nil)
	if !strings.Contains(buf.String(), "Error samples:") || !strings.Contains(buf.String(), "[conn x2]") {
		t.Errorf("report missing error samples:\n%s", buf.String())
	}
}

func TestStatsHandler_textAndJSON(t *testing.T) {
	c := populatedReportCounter(t)
	h := statsHandler(c, func() time.Time { return time.Now().Add(-time.Second) }, 100, "test")

	// Plain text default
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/stats", nil))
	if !strings.Contains(rec.Body.String(), "Sent: 5") {
		t.Errorf("plain /stats missing Sent: 5:\n%s", rec.Body.String())
	}

	// JSON via query param
	recJSON := httptest.NewRecorder()
	h.ServeHTTP(recJSON, httptest.NewRequest(http.MethodGet, "/stats?format=json", nil))
	var rep JSONReport
	if err := json.Unmarshal(recJSON.Body.Bytes(), &rep); err != nil {
		t.Fatalf("/stats?format=json invalid JSON: %v\n%s", err, recJSON.Body.String())
	}
	if rep.Sent != 5 || rep.Received != 3 {
		t.Errorf("unexpected JSON stats: sent=%d recv=%d", rep.Sent, rep.Received)
	}
}

func TestResolveBody(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "body.json")
	if err := os.WriteFile(f, []byte(`{"ok":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := resolveBody("plain"); err != nil || got != "plain" {
		t.Errorf("plain: got %q, %v", got, err)
	}
	if got, err := resolveBody("@" + f); err != nil || got != `{"ok":true}` {
		t.Errorf("@file: got %q, %v", got, err)
	}
	if got, err := resolveBody("@@literal"); err != nil || got != "@literal" {
		t.Errorf("@@escape: got %q, %v", got, err)
	}
	if _, err := resolveBody("@"); err == nil {
		t.Error("expected error for bare @")
	}
	if _, err := resolveBody("@" + filepath.Join(dir, "nope.json")); err == nil {
		t.Error("expected error for missing @file")
	}
}

func TestHammer_bodyAssertionsAndBytesAndTiming(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ok" {
			io.WriteString(w, `{"code":0,"status":"ok"}`)
			return
		}
		io.WriteString(w, `{"code":5001,"error":"rate limited"}`)
	}))
	defer srv.Close()

	// Passing assertion
	profOK, err := profile.SingleCall("GET", srv.URL+"/ok", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	profOK.ApplyDefaultAssertions(`"code":0`, `"error"`)
	cOK := newTestCounter(t, profOK, time.Second, time.Second)
	cOK.hammer(context.Background())
	repOK := cOK.buildJSONReport(time.Now().Add(-time.Second), time.Now(), 10, "ok")
	if repOK.Received != 1 || repOK.Errors != 0 {
		t.Errorf("expected passing assertion: recv=%d errs=%d", repOK.Received, repOK.Errors)
	}
	if repOK.BytesReceived != int64(len(`{"code":0,"status":"ok"}`)) {
		t.Errorf("BytesReceived = %d", repOK.BytesReceived)
	}
	if repOK.TimingMs == nil {
		t.Error("expected TimingMs to be populated from httptrace")
	}

	// Failing assertion (HTTP 200 but business error in body)
	profFail, err := profile.SingleCall("GET", srv.URL+"/fail", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	profFail.ApplyDefaultAssertions(`"code":0`, "")
	cFail := newTestCounter(t, profFail, time.Second, time.Second)
	cFail.hammer(context.Background())
	if cFail.recvCount.Load() != 0 || cFail.errCount.Load() != 1 || cFail.netErrCounts[netErrAssertion].Load() != 1 {
		t.Errorf("expected assertion failure: recv=%d err=%d assertion=%d",
			cFail.recvCount.Load(), cFail.errCount.Load(), cFail.netErrCounts[netErrAssertion].Load())
	}
	if len(cFail.errorSamplesSnapshot()) == 0 {
		t.Error("expected error sample recorded for assertion failure")
	}
}

func TestHammer_multiValueHeadersAndProtocolOptions(t *testing.T) {
	var gotTags []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotTags = append([]string(nil), r.Header.Values("X-Tag")...)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	prof, err := profile.SingleCallWithHeaderList("GET", srv.URL, "", "", []profile.HeaderKV{
		{Key: "X-Tag", Value: "alpha"},
		{Key: "X-Tag", Value: "beta"},
	})
	if err != nil {
		t.Fatal(err)
	}
	c, err := newCounterWithOptions(prof, time.Second, time.Second, transportOptions{
		http1Only:        true,
		disableKeepAlive: true,
	}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	tr := c.client.Transport.(*http.Transport)
	if tr.ForceAttemptHTTP2 || !tr.DisableKeepAlives {
		t.Errorf("transport opts not applied: H2=%v DisableKA=%v", tr.ForceAttemptHTTP2, tr.DisableKeepAlives)
	}
	c.hammer(context.Background())
	if strings.Join(gotTags, ",") != "alpha,beta" {
		t.Errorf("X-Tag values = %v; want [alpha beta]", gotTags)
	}

	// Partial mTLS flags fail clearly.
	if _, err := newCounterWithOptions(prof, time.Second, time.Second, transportOptions{certFile: "only-cert.pem"}, false, nil); err == nil {
		t.Error("expected error when -cert set without -key")
	}
}

func TestMetricsHandler_prometheusFormat(t *testing.T) {
	c := populatedReportCounter(t)
	rec := httptest.NewRecorder()
	metricsHandler(c).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := rec.Body.String()
	for _, want := range []string{
		"hammer_requests_sent_total 5",
		"hammer_requests_received_total 3",
		`hammer_status_code_total{code="200"} 3`,
		`hammer_latency_ms{quantile="0.99"}`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics missing %q:\n%s", want, body)
		}
	}
}

func TestRenderLatencyHistogram(t *testing.T) {
	c := populatedReportCounter(t)
	var buf bytes.Buffer
	withColorState(t, true, false)
	c.report(&buf, nil)
	if !strings.Contains(stripANSI(buf.String()), "Latency distribution:") {
		t.Errorf("expected TTY ASCII histogram in color report:\n%s", stripANSI(buf.String()))
	}
}

func TestCheckExpectJSONAndKVFlag(t *testing.T) {
	body := `{"code": 0, "ok": true, "meta": null, "data": {"status": "ready", "items": [{"id": 42}]}}`
	if err := checkExpectJSON(body, map[string]string{
		"code":            "0",
		"ok":              "true",
		"meta":            "null",
		"data.status":     "ready",
		"data.items.0.id": "42",
	}); err != nil {
		t.Fatalf("valid expectations failed: %v", err)
	}
	if err := checkExpectJSON(body, map[string]string{"code": "1"}); err == nil {
		t.Error("expected mismatch error for code=1")
	}
	if err := checkExpectJSON(body, map[string]string{"data.missing": "x"}); err == nil {
		t.Error("expected missing field error")
	}
	if err := checkExpectJSON("not-json", map[string]string{"code": "0"}); err == nil {
		t.Error("expected invalid JSON error")
	}

	kv := &kvFlag{}
	if err := kv.Set("data.status=ready"); err != nil {
		t.Fatalf("kvFlag.Set: %v", err)
	}
	if kv.Map()["data.status"] != "ready" {
		t.Errorf("kvFlag.Map() = %v", kv.Map())
	}
	if err := (&kvFlag{}).Set("no-equals"); err == nil {
		t.Error("expected error for missing '='")
	}
}

func TestJSONSchemaFilesValid(t *testing.T) {
	for _, p := range []string{"schemas/profile.schema.json", "schemas/report.schema.json"} {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		var doc map[string]any
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatalf("%s invalid JSON: %v", p, err)
		}
		if _, ok := doc["$schema"]; !ok {
			t.Errorf("%s missing $schema key", p)
		}
	}
}

func TestBuildJSONReport_includesDerivedMetrics(t *testing.T) {
	codes := []int{200, 200, 200, 500}
	var idx atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		i := int(idx.Add(1)-1) % len(codes)
		w.WriteHeader(codes[i])
	}))
	defer srv.Close()

	prof := loadOneCallProfile(t, srv.URL, "GET", "", "")
	c := newTestCounter(t, prof, time.Second, time.Second)
	for i := 0; i < len(codes); i++ {
		c.hammer(context.Background())
	}

	start := time.Now().Add(-2 * time.Second)
	r := c.buildJSONReport(start, time.Now(), 100, "fake.json")

	// 1 error out of 4 completed → 0.25.
	if r.ErrorRate != 0.25 {
		t.Errorf("ErrorRate=%v, want 0.25", r.ErrorRate)
	}
	if r.AchievedRPS <= 0 {
		t.Errorf("AchievedRPS=%v, want > 0", r.AchievedRPS)
	}
}

func make100() []float64 {
	v := make([]float64, 100)
	for i := range v {
		v[i] = float64(i + 1)
	}
	return v
}

func TestPercentile(t *testing.T) {
	tests := []struct {
		name  string
		input []float64
		q     float64
		want  float64
	}{
		{"empty", nil, 0.5, 0},
		{"single", []float64{42}, 0.5, 42},
		{"p50", []float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, 0.50, 5},
		{"p90", []float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, 0.90, 9},
		{"p99-of-10", []float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, 0.99, 9}, // int(0.99*9)=8 → 9
		{"p99-of-100", make100(), 0.99, 99},                              // int(0.99*99)=98 → values[98]=99
		{"min", []float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, 0, 1},
		{"q-clamped-low", []float64{1, 2, 3}, -1, 1},
		{"q-clamped-high", []float64{1, 2, 3}, 2, 3},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := percentile(tc.input, tc.q); got != tc.want {
				t.Errorf("percentile(%v, %v)=%v, want %v", tc.input, tc.q, got, tc.want)
			}
		})
	}
}
