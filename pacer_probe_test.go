package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseStages(t *testing.T) {
	stages, err := parseStages("20:10s, 50:20s, 100:1m")
	if err != nil {
		t.Fatalf("parseStages: %v", err)
	}
	if len(stages) != 3 || stages[0].RPS != 20 || stages[0].Duration != 10*time.Second || stages[2].RPS != 100 {
		t.Errorf("unexpected stages: %+v", stages)
	}
	for _, bad := range []string{"bad", "0:10s", "50:0s", "50:-1s", "abc:5s", "50:nope"} {
		if _, err := parseStages(bad); err == nil {
			t.Errorf("parseStages(%q) = nil; want error", bad)
		}
	}
}

func TestRateSchedule_rpsAt(t *testing.T) {
	ramp := rateSchedule{targetRPS: 100, rampUp: 10 * time.Second}
	if r, done := ramp.rpsAt(0); done || r != 10 {
		t.Errorf("ramp t=0: %d,%v; want 10,false", r, done)
	}
	if r, done := ramp.rpsAt(5 * time.Second); done || r != 55 {
		t.Errorf("ramp t=5s: %d,%v; want 55,false", r, done)
	}
	if r, done := ramp.rpsAt(12 * time.Second); done || r != 100 {
		t.Errorf("ramp t=12s: %d,%v; want 100,false", r, done)
	}

	staged := rateSchedule{stages: []Stage{{RPS: 20, Duration: 5 * time.Second}, {RPS: 80, Duration: 10 * time.Second}}}
	if r, done := staged.rpsAt(2 * time.Second); done || r != 20 {
		t.Errorf("stage 0: %d,%v", r, done)
	}
	if r, done := staged.rpsAt(7 * time.Second); done || r != 80 {
		t.Errorf("stage 1: %d,%v", r, done)
	}
	if _, done := staged.rpsAt(16 * time.Second); !done {
		t.Error("expected done=true after all stages")
	}
}

func TestRunProbe_findsMaxSafeRPSAndBreakingPoint(t *testing.T) {
	var inFlight atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Healthy fast server so steps pass cleanly up to max-rps.
		inFlight.Add(1)
		defer inFlight.Add(-1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	var code int
	out := captureStdout(t, func() {
		code = runProbe([]string{
			"-url", srv.URL,
			"-start-rps", "20",
			"-step-rps", "20",
			"-max-rps", "40",
			"-step-duration", "120ms",
			"-drain", "200ms",
			"-max-error-rate", "0.01",
			"-output", "json",
			"-quiet",
		})
	})
	if code != exitOK {
		t.Fatalf("probe exit=%d; want %d\n%s", code, exitOK, out)
	}
	var rep ProbeReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("invalid probe JSON: %v\n%s", err, out)
	}
	if rep.MaxSafeRPS != 40 || len(rep.Steps) != 2 {
		t.Errorf("unexpected probe report: maxSafe=%d steps=%d", rep.MaxSafeRPS, len(rep.Steps))
	}

	// Server returning 500 fails at start-rps -> exit 1 with MaxSafeRPS == 0.
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer errSrv.Close()

	outFail := captureStdout(t, func() {
		code = runProbe([]string{
			"-url", errSrv.URL,
			"-start-rps", "20",
			"-step-rps", "20",
			"-max-rps", "60",
			"-step-duration", "120ms",
			"-drain", "200ms",
			"-quiet",
		})
	})
	if code != exitChecks {
		t.Fatalf("failing probe exit=%d; want %d", code, exitChecks)
	}
	if !strings.Contains(outFail, "=== Capacity Probe ===") || !strings.Contains(outFail, "Max safe RPS:") {
		t.Errorf("unexpected text probe output:\n%s", outFail)
	}
}

func TestRunProbe_adaptiveDoublingAndBinarySearch(t *testing.T) {
	// Adaptive mode should exponentially double (10 -> 20 -> 40 -> 80) on a fast server.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	var code int
	out := captureStdout(t, func() {
		code = runProbe([]string{
			"-url", srv.URL,
			"-adaptive",
			"-start-rps", "10",
			"-max-rps", "80",
			"-precision", "10",
			"-step-duration", "80ms",
			"-drain", "100ms",
			"-output", "json",
			"-quiet",
		})
	})
	if code != exitOK {
		t.Fatalf("adaptive probe exit=%d; want 0\n%s", code, out)
	}
	var rep ProbeReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("invalid adaptive probe JSON: %v\n%s", err, out)
	}
	if rep.Mode != "adaptive" || rep.MaxSafeRPS != 80 || len(rep.Steps) != 4 {
		t.Errorf("unexpected adaptive report: mode=%q maxSafe=%d steps=%d", rep.Mode, rep.MaxSafeRPS, len(rep.Steps))
	}
}

func TestRunProbe_usageErrors(t *testing.T) {
	if code := runProbe([]string{"-h"}); code != exitOK {
		t.Errorf("-h exit=%d; want 0", code)
	}
	if code := runProbe([]string{"-start-rps", "0", "-url", "http://x"}); code != exitUsage {
		t.Errorf("start-rps 0 exit=%d; want 2", code)
	}
	if code := runProbe([]string{"-start-rps", "50", "-max-rps", "10", "-url", "http://x"}); code != exitUsage {
		t.Errorf("max < start exit=%d; want 2", code)
	}
}

func TestWriteCompletion(t *testing.T) {
	for _, sh := range []string{"bash", "zsh", "fish"} {
		var buf bytes.Buffer
		if err := writeCompletion(&buf, sh); err != nil {
			t.Errorf("writeCompletion(%q): %v", sh, err)
		}
		if !strings.Contains(buf.String(), "hammer") {
			t.Errorf("completion for %q missing hammer", sh)
		}
	}
	var buf bytes.Buffer
	if err := writeCompletion(&buf, "powershell"); err == nil {
		t.Error("expected error for unsupported shell")
	}
	if code := runCompletion([]string{"-h"}); code != exitOK {
		t.Errorf("completion -h exit=%d; want 0", code)
	}
	if code := runCompletion(nil); code != exitUsage {
		t.Errorf("completion no args exit=%d; want 2", code)
	}
}
