package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenchaoyi/hammer/profile"
)

func TestEngine_TruncatedAndTimedOutBodyReadErrors(t *testing.T) {
	// 1. Server sends HTTP 200 with Content-Length: 1000, writes 5 bytes, then drops TCP.
	truncSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack", http.StatusInternalServerError)
			return
		}
		conn, buf, err := hj.Hijack()
		if err != nil {
			return
		}
		_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 1000\r\nContent-Type: application/json\r\n\r\n{\"a\":")
		_ = buf.Flush()
		_ = conn.Close()
	}))
	defer truncSrv.Close()

	for _, withAssert := range []bool{false, true} {
		prof, err := profile.SingleCall("GET", truncSrv.URL, "", "", nil)
		if err != nil {
			t.Fatal(err)
		}
		if withAssert {
			prof.ApplyDefaultJSONAssertions(map[string]string{"a": "1"})
		}
		c, err := newCounter(prof, 2*time.Second, time.Second, "", false, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		c.quiet = true
		c.hammer(context.Background())
		rep := c.buildJSONReport(time.Now().Add(-time.Second), time.Now(), 1, "trunc")
		c.Close()

		if rep.Received != 0 || rep.Errors != 1 || rep.Sent != 1 {
			t.Fatalf("withAssert=%v: truncated 200 must fail (sent=%d recv=%d err=%d)",
				withAssert, rep.Sent, rep.Received, rep.Errors)
		}
		if c.netErrCounts[netErrConn].Load() != 1 {
			t.Fatalf("withAssert=%v: expected netErrConn=1, got %d (netErrs=%+v)",
				withAssert, c.netErrCounts[netErrConn].Load(), rep.NetworkErrors)
		}
	}

	// 2. Server flushes 200 headers immediately, then stalls mid-body beyond Client.Timeout.
	slowBodySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("part1"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-time.After(300 * time.Millisecond):
			_, _ = w.Write([]byte("part2"))
		case <-r.Context().Done():
		}
	}))
	defer slowBodySrv.Close()

	prof2, err := profile.SingleCall("GET", slowBodySrv.URL, "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	c2, err := newCounter(prof2, 60*time.Millisecond, time.Second, "", false, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	c2.quiet = true
	c2.hammer(context.Background())
	rep2 := c2.buildJSONReport(time.Now().Add(-time.Second), time.Now(), 1, "slow-body")
	c2.Close()

	if rep2.Received != 0 || rep2.Errors != 1 {
		t.Fatalf("mid-body timeout must fail: sent=%d recv=%d err=%d", rep2.Sent, rep2.Received, rep2.Errors)
	}
	if c2.netErrCounts[netErrTimeout].Load() != 1 {
		t.Fatalf("mid-body timeout should classify as timeout, got netErrs=%+v", rep2.NetworkErrors)
	}
}

func TestEngine_Redirect307PostBodyAndGzipAssertions(t *testing.T) {
	var seenBodies atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/old", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/new", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("/new", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.Method == http.MethodPost && string(b) == `{"order":1}` {
			seenBodies.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		w.WriteHeader(http.StatusBadRequest)
	})
	mux.HandleFunc("/gzip", func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Type", "application/json")
			gz := gzip.NewWriter(w)
			_, _ = gz.Write([]byte(`{"code":0,"compressed":true}`))
			_ = gz.Close()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"compressed":false}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// 1. Concurrent 307 redirect preserving POST body via preparedCall.GetBody under -race.
	prof, err := profile.SingleCall("POST", srv.URL+"/old", `{"order":1}`, "REST", map[string]string{
		"X-One": "1",
		"X-Two": "2",
	})
	if err != nil {
		t.Fatal(err)
	}
	c, err := newCounter(prof, 5*time.Second, time.Second, "", false, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.quiet = true
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				c.hammer(context.Background())
			}
		}()
	}
	wg.Wait()
	c.Close()
	if c.recvCount.Load() != 40 || c.errCount.Load() != 0 || seenBodies.Load() != 40 {
		t.Fatalf("307 POST redirect failed: recv=%d err=%d seenBodies=%d",
			c.recvCount.Load(), c.errCount.Load(), seenBodies.Load())
	}

	// 2. Transparent gzip decompression + -expect-json assertion.
	profGz, _ := profile.SingleCall("GET", srv.URL+"/gzip", "", "", nil)
	profGz.ApplyDefaultJSONAssertions(map[string]string{"code": "0", "compressed": "true"})
	cGz, err := newCounterWithOptions(profGz, 5*time.Second, time.Second, transportOptions{}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	cGz.quiet = true
	cGz.hammer(context.Background())
	cGz.Close()
	if cGz.recvCount.Load() != 1 || cGz.errCount.Load() != 0 {
		t.Fatalf("gzip + ExpectJSON failed: recv=%d err=%d", cGz.recvCount.Load(), cGz.errCount.Load())
	}

	// 3. -disable-compression sees uncompressed path.
	profNoGz, _ := profile.SingleCall("GET", srv.URL+"/gzip", "", "", nil)
	profNoGz.ApplyDefaultJSONAssertions(map[string]string{"code": "0", "compressed": "false"})
	cNoGz, err := newCounterWithOptions(profNoGz, 5*time.Second, time.Second, transportOptions{
		disableCompression: true,
	}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	cNoGz.quiet = true
	cNoGz.hammer(context.Background())
	cNoGz.Close()
	if cNoGz.recvCount.Load() != 1 || cNoGz.errCount.Load() != 0 {
		t.Fatalf("-disable-compression + ExpectJSON failed: recv=%d err=%d", cNoGz.recvCount.Load(), cNoGz.errCount.Load())
	}
}

func TestEdge_ProxyValidation_MetricsSum_RunHelp_ProbeSlow(t *testing.T) {
	// Proxy URL missing scheme or host fails fast.
	for _, bad := range []string{"127.0.0.1:8888", "not-a-url", "http://"} {
		if _, err := buildTransport(transportOptions{proxyURL: bad}); err == nil {
			t.Errorf("buildTransport accepted invalid proxy %q", bad)
		}
	}

	// Prometheus /metrics emits hammer_latency_ms_sum alongside _count.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	prof, _ := profile.SingleCall("GET", srv.URL, "", "", nil)
	c, _ := newCounter(prof, 5*time.Second, time.Second, "", false, false, nil)
	c.quiet = true
	c.hammer(context.Background())
	rec := httptest.NewRecorder()
	metricsHandler(c)(rec, httptest.NewRequest("GET", "/metrics", nil))
	c.Close()
	body := rec.Body.String()
	for _, want := range []string{"hammer_latency_ms_sum ", "hammer_latency_ms_count 1"} {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics missing %q:\n%s", want, body)
		}
	}

	// In-process runHelp coverage for every topic & error cases.
	for _, args := range [][]string{
		nil,
		{"help"},
		{"version"},
		{"completion"},
	} {
		var code int
		_ = captureStdout(t, func() { code = runHelp(args) })
		if code != exitOK {
			t.Errorf("runHelp(%v) = %d; want 0", args, code)
		}
	}
	for _, topic := range []string{"probe", "compare", "from-curl", "selftest", "update"} {
		var code int
		_ = captureFile(t, &os.Stderr, func() { code = runHelp([]string{topic}) })
		if code != exitOK {
			t.Errorf("runHelp(%q) = %d; want 0", topic, code)
		}
	}
	if code := runHelp([]string{"unknown-topic"}); code != exitUsage {
		t.Errorf("runHelp(unknown) = %d; want 2", code)
	}
	if code := runHelp([]string{"probe", "extra"}); code != exitUsage {
		t.Errorf("runHelp(extra) = %d; want 2", code)
	}

	// probe rejects negative -slow and absurdly huge -max-rps.
	if code := runProbe([]string{"-url", srv.URL, "-slow", "-1s"}); code != exitUsage {
		t.Errorf("probe -slow -1s = %d; want 2", code)
	}
	if code := runProbe([]string{"-url", srv.URL, "-max-rps", "2000000000"}); code != exitUsage {
		t.Errorf("probe huge -max-rps = %d; want 2", code)
	}

	// runDryRun catches malformed rendered URLs / missing scheme upfront.
	for _, badURL := range []string{"http://[::1", "/relative/path"} {
		badProf, err := profile.SingleCall("GET", badURL, "", "", nil)
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if code := runDryRun(&buf, badProf, badURL, "text"); code != exitSetup {
			t.Errorf("runDryRun(%q) = %d; want %d", badURL, code, exitSetup)
		}
	}
}

func TestWorkerPool_NoGoroutineLeakAfterClose(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	// Settle baseline goroutine count.
	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	before := runtime.NumGoroutine()

	prof, err := profile.SingleCall("GET", srv.URL, "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	c, err := newCounter(prof, 5*time.Second, time.Second, "", false, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.quiet = true

	ctx := context.Background()
	wp := newWorkerPoolWithIdle(0, 50*time.Millisecond, func(rec bool) {
		c.hammerRequest(ctx, rec)
	})
	for i := 0; i < 200; i++ {
		wp.Submit(ctx, true)
	}
	wp.WaitTasks()
	wp.Close()
	c.Close()

	// Allow closed transport reader/writer goroutines to exit.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= before+4 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	after := runtime.NumGoroutine()
	t.Fatalf("goroutine count did not return near baseline: before=%d after=%d", before, after)
}

func TestUpdate_CheckSamePinnedVersion(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tag := strings.TrimPrefix(r.URL.Path, "/repos/test/repo/releases/tags/")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"tag_name": tag})
	}))
	defer srv.Close()

	origAPI, origVer := apiBaseURL, version
	apiBaseURL = srv.URL
	version = "v1.9.0"
	t.Cleanup(func() {
		apiBaseURL = origAPI
		version = origVer
	})
	t.Setenv("HAMMER_REPO", "test/repo")

	// Same pinned tag -> update_available must be false.
	var code int
	out := captureStdout(t, func() {
		code = runUpdate([]string{"-check", "-version", "v1.9.0", "-json"})
	})
	if code != exitOK {
		t.Fatalf("code=%d", code)
	}
	var st struct {
		Current         string `json:"current"`
		Latest          string `json:"latest"`
		UpdateAvailable bool   `json:"update_available"`
	}
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		t.Fatalf("unmarshal: %v (%s)", err, out)
	}
	if st.UpdateAvailable {
		t.Fatalf("expected update_available=false when current==target (v1.9.0), got %+v", st)
	}

	// Different pinned tag -> update_available must be true.
	out2 := captureStdout(t, func() {
		code = runUpdate([]string{"-check", "-version", "v1.8.0", "-json"})
	})
	if code != exitOK {
		t.Fatalf("code=%d", code)
	}
	if err := json.Unmarshal([]byte(out2), &st); err != nil || !st.UpdateAvailable {
		t.Fatalf("expected update_available=true when switching pinned tag, err=%v st=%+v", err, st)
	}
}

func TestEngine_ApplyRequestHeadersMultiValueInlineAndMap(t *testing.T) {
	// Exercise both <=8 (inline scan) and >8 (map) paths in applyRequestHeaders.
	for _, n := range []int{3, 12} {
		hdrs := make([]profile.HeaderKV, 0, n+2)
		hdrs = append(hdrs,
			profile.HeaderKV{Key: "Host", Value: "vhost.example"},
			profile.HeaderKV{Key: "X-Tag", Value: "a"},
			profile.HeaderKV{Key: "x-tag", Value: "b"},
		)
		for i := 0; i < n; i++ {
			hdrs = append(hdrs, profile.HeaderKV{Key: "X-K-" + string(rune('A'+i)), Value: "v"})
		}
		req, _ := http.NewRequest("POST", "http://127.0.0.1/x", bytes.NewReader([]byte("{}")))
		applyRequestHeaders(req, "POST", "REST", true, "hammer/test", hdrs)
		if req.Host != "vhost.example" {
			t.Fatalf("n=%d Host=%q", n, req.Host)
		}
		tags := req.Header.Values("X-Tag")
		if len(tags) != 2 || tags[0] != "a" || tags[1] != "b" {
			t.Fatalf("n=%d X-Tag=%v", n, tags)
		}
	}
}
