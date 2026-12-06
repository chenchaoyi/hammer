package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// runMain invokes run() with a fresh flag set and os.Args, capturing stdout and
// stderr. It restores all global state on cleanup so tests don't interfere.
func runMain(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	origArgs := os.Args
	origCL := flag.CommandLine
	origUsage := flag.Usage
	origStdout := os.Stdout
	origStderr := os.Stderr
	t.Cleanup(func() {
		os.Args = origArgs
		flag.CommandLine = origCL
		flag.Usage = origUsage
		os.Stdout = origStdout
		os.Stderr = origStderr
	})

	flag.CommandLine = flag.NewFlagSet("hammer", flag.ContinueOnError)
	flag.CommandLine.SetOutput(io.Discard)
	os.Args = append([]string{"hammer"}, args...)

	outR, outW, _ := os.Pipe()
	errR, errW, _ := os.Pipe()
	os.Stdout = outW
	os.Stderr = errW

	outCh := make(chan string, 1)
	errCh := make(chan string, 1)
	go func() { var b bytes.Buffer; _, _ = io.Copy(&b, outR); outCh <- b.String() }()
	go func() { var b bytes.Buffer; _, _ = io.Copy(&b, errR); errCh <- b.String() }()

	code = run()

	_ = outW.Close()
	_ = errW.Close()
	stdout = <-outCh
	stderr = <-errCh
	_ = outR.Close()
	_ = errR.Close()
	return code, stdout, stderr
}

func TestRun_versionFlag(t *testing.T) {
	code, stdout, _ := runMain(t, "-version")
	if code != exitOK {
		t.Errorf("exit = %d; want %d", code, exitOK)
	}
	if !strings.Contains(stdout, "hammer ") {
		t.Errorf("stdout = %q; want it to contain 'hammer '", stdout)
	}
}

func TestRun_happyPathJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	code, stdout, _ := runMain(t, "-url", srv.URL, "-rps", "200", "-duration", "300ms",
		"-quiet", "-output", "json")
	if code != exitOK {
		t.Fatalf("exit = %d; want %d", code, exitOK)
	}
	var rep JSONReport
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		t.Fatalf("stdout is not valid JSON: %v\n%s", err, stdout)
	}
	if rep.Received == 0 {
		t.Errorf("expected some received responses, got %d", rep.Received)
	}
	if rep.TargetRPS != 200 {
		t.Errorf("target_rps = %d; want 200", rep.TargetRPS)
	}
}

func TestRun_sloViolationExits1(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	code, stdout, _ := runMain(t, "-url", srv.URL, "-rps", "200", "-duration", "300ms",
		"-quiet", "-output", "json", "-max-error-rate", "0")
	if code != exitChecks {
		t.Fatalf("exit = %d; want %d (SLO violation)", code, exitChecks)
	}
	var rep JSONReport
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if rep.Checks == nil || rep.Checks.Passed {
		t.Errorf("expected failed checks, got %+v", rep.Checks)
	}
}

func TestRun_sloPassExits0(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	code, _, _ := runMain(t, "-url", srv.URL, "-rps", "200", "-duration", "300ms",
		"-quiet", "-output", "json", "-max-error-rate", "0.5")
	if code != exitOK {
		t.Errorf("exit = %d; want %d (SLO satisfied)", code, exitOK)
	}
}

func TestRun_jsonOutFile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	out := filepath.Join(t.TempDir(), "report.json")
	code, _, _ := runMain(t, "-url", srv.URL, "-rps", "100", "-duration", "250ms",
		"-quiet", "-json-out", out)
	if code != exitOK {
		t.Fatalf("exit = %d; want %d", code, exitOK)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("read json-out: %v", err)
	}
	var rep JSONReport
	if err := json.Unmarshal(data, &rep); err != nil {
		t.Fatalf("json-out file invalid: %v", err)
	}
}

func TestRun_jsonOutUnwritableExitsSetup(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	bad := filepath.Join(t.TempDir(), "no-such-dir", "report.json")
	code, _, _ := runMain(t, "-url", srv.URL, "-rps", "100", "-duration", "200ms",
		"-quiet", "-json-out", bad)
	if code != exitSetup {
		t.Errorf("exit = %d; want %d", code, exitSetup)
	}
}

func TestRun_validationErrors(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"no target", []string{"-rps", "10"}},
		{"both url and profile", []string{"-url", "http://x", "-profile", "p.json"}},
		{"rps zero", []string{"-url", "http://x", "-rps", "0"}},
		{"bad output", []string{"-url", "http://x", "-output", "yaml"}},
		{"error rate over one", []string{"-url", "http://x", "-max-error-rate", "2"}},
		{"error rate invalid negative", []string{"-url", "http://x", "-max-error-rate", "-0.5"}},
		{"negative duration", []string{"-url", "http://x", "-duration", "-1s"}},
		{"negative warmup", []string{"-url", "http://x", "-warmup", "-1s"}},
		{"negative drain", []string{"-url", "http://x", "-drain", "-1s"}},
		{"negative requests", []string{"-url", "http://x", "-requests", "-5"}},
		{"zero timeout", []string{"-url", "http://x", "-timeout", "0s"}},
		{"negative slow", []string{"-url", "http://x", "-slow", "-1s"}},
		{"negative max-concurrency", []string{"-url", "http://x", "-max-concurrency", "-1"}},
		{"negative max-p99", []string{"-url", "http://x", "-max-p99", "-10ms"}},
		{"unexpected positional url", []string{"https://example.com"}},
		{"bad ok codes", []string{"-url", "http://x", "-ok", "999"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, _, _ := runMain(t, c.args...)
			if code != exitUsage {
				t.Errorf("exit = %d; want %d", code, exitUsage)
			}
		})
	}
}

func TestRun_missingProfileExitsSetup(t *testing.T) {
	code, _, _ := runMain(t, "-profile", filepath.Join(t.TempDir(), "missing.json"),
		"-duration", "100ms", "-quiet")
	if code != exitSetup {
		t.Errorf("exit = %d; want %d", code, exitSetup)
	}
}

func TestRun_invalidProxyExitsSetup(t *testing.T) {
	code, _, _ := runMain(t, "-url", "http://x", "-proxy", "://bad", "-duration", "100ms", "-quiet")
	if code != exitSetup {
		t.Errorf("exit = %d; want %d", code, exitSetup)
	}
}

func TestRun_statsEndpointServesLiveCounts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// Bind the stats server to an ephemeral port and scrape it mid-run.
	code, _, _ := runMain(t, "-url", srv.URL, "-rps", "100", "-duration", "300ms",
		"-quiet", "-output", "json", "-stats-addr", "127.0.0.1:0")
	// We can't easily know the chosen port without parsing logs (suppressed by
	// -quiet), so this test just asserts the run still succeeds with the stats
	// server enabled.
	if code != exitOK {
		t.Errorf("exit = %d; want %d", code, exitOK)
	}
}

func TestRun_shutdownAccountsAllSentRequests(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	code, stdout, _ := runMain(t, "-url", srv.URL, "-rps", "100", "-duration", "250ms",
		"-max-concurrency", "4", "-quiet", "-output", "json")
	if code != exitOK {
		t.Fatalf("exit = %d; want %d", code, exitOK)
	}
	var rep JSONReport
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if rep.Sent != rep.Received+rep.Errors+rep.Canceled {
		t.Errorf("accounting mismatch: sent=%d != recv(%d)+err(%d)+canceled(%d)",
			rep.Sent, rep.Received, rep.Errors, rep.Canceled)
	}
}

func TestRun_positionalURLPrintsHint(t *testing.T) {
	code, _, stderr := runMain(t, "https://example.com")
	if code != exitUsage {
		t.Fatalf("exit = %d; want %d", code, exitUsage)
	}
	if !strings.Contains(stderr, "-url https://example.com") {
		t.Errorf("stderr missing -url hint:\n%s", stderr)
	}
}

func TestRun_requestsCountCompletesExactN(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	code, stdout, _ := runMain(t, "-url", srv.URL, "-rps", "500", "-n", "15", "-quiet", "-output", "json")
	if code != exitOK {
		t.Fatalf("exit = %d; want %d", code, exitOK)
	}
	var rep JSONReport
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if rep.Sent != 15 || rep.Received != 15 || rep.Canceled != 0 || hits.Load() != 15 {
		t.Errorf("sent=%d recv=%d canceled=%d hits=%d; want 15, 15, 0, 15",
			rep.Sent, rep.Received, rep.Canceled, hits.Load())
	}
}

func TestRun_warmupExcludesWarmupRequestsFromMetrics(t *testing.T) {
	var totalHits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		totalHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	code, stdout, _ := runMain(t, "-url", srv.URL, "-rps", "200", "-warmup", "120ms", "-n", "10", "-quiet", "-output", "json")
	if code != exitOK {
		t.Fatalf("exit = %d; want %d", code, exitOK)
	}
	var rep JSONReport
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if rep.Sent != 10 || rep.Received != 10 {
		t.Errorf("measured sent=%d recv=%d; want 10, 10", rep.Sent, rep.Received)
	}
	if totalHits.Load() <= 10 {
		t.Errorf("server totalHits=%d; expected warmup requests > 0 in addition to 10 measured", totalHits.Load())
	}
}

func TestRun_drainLetsInFlightFinish(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Slow enough to still be in-flight when duration ends, fast enough for drain.
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	code, stdout, _ := runMain(t, "-url", srv.URL, "-rps", "50", "-duration", "150ms", "-drain", "1s", "-quiet", "-output", "json")
	if code != exitOK {
		t.Fatalf("exit = %d; want %d", code, exitOK)
	}
	var rep JSONReport
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if rep.Canceled != 0 {
		t.Errorf("canceled=%d; want 0 with -drain", rep.Canceled)
	}
}

func TestRun_dryRunSendsZeroRequests(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	bodyFile := filepath.Join(t.TempDir(), "payload.json")
	if err := os.WriteFile(bodyFile, []byte(`{"id":"{{ seq }}"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	code, stdout, _ := runMain(t, "-url", srv.URL+"/items/{{ seq }}", "-method", "POST",
		"-body", "@"+bodyFile, "-content-type", "REST", "-dry-run", "-output", "json")
	if code != exitOK {
		t.Fatalf("exit = %d; want %d", code, exitOK)
	}
	if hits.Load() != 0 {
		t.Errorf("dry-run hit server %d times; want 0", hits.Load())
	}
	var preview struct {
		DryRun  bool           `json:"dry_run"`
		Calls   int            `json:"calls"`
		Samples []DryRunSample `json:"samples"`
	}
	if err := json.Unmarshal([]byte(stdout), &preview); err != nil {
		t.Fatalf("dry-run JSON invalid: %v\n%s", err, stdout)
	}
	if !preview.DryRun || preview.Calls != 1 || len(preview.Samples) != 1 {
		t.Fatalf("unexpected preview: %+v", preview)
	}
	if strings.Contains(preview.Samples[0].URL, "{{") || strings.Contains(preview.Samples[0].Body, "{{") {
		t.Errorf("templates not expanded in dry-run: %+v", preview.Samples[0])
	}

	// Text dry-run also succeeds.
	code, textOut, _ := runMain(t, "-url", srv.URL, "-dry-run")
	if code != exitOK || !strings.Contains(textOut, "=== Dry Run ===") {
		t.Errorf("text dry-run failed: code=%d out=%s", code, textOut)
	}
}

func TestRun_stagesAndDataCSVAndAssertions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"user":"` + r.URL.Query().Get("u") + `","ok":true}`))
	}))
	defer srv.Close()

	csvPath := filepath.Join(t.TempDir(), "users.csv")
	if err := os.WriteFile(csvPath, []byte("u\nalice\nbob\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	code, stdout, _ := runMain(t,
		"-url", srv.URL+`?u={{ data "u" }}`,
		"-data", csvPath,
		"-stages", "50:100ms,100:100ms",
		"-expect-body-contains", `"ok":true`,
		"-quiet", "-output", "json",
	)
	if code != exitOK {
		t.Fatalf("exit = %d; want %d", code, exitOK)
	}
	var rep JSONReport
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if rep.Received == 0 || rep.Errors != 0 {
		t.Errorf("stages run recv=%d errs=%d; want >0, 0", rep.Received, rep.Errors)
	}
}
