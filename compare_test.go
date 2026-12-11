package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTempReport(t *testing.T, name string, rep *JSONReport) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := writeJSONReport(p, rep); err != nil {
		t.Fatalf("writeTempReport: %v", err)
	}
	return p
}

func TestParsePercentFlag(t *testing.T) {
	cases := []struct {
		in     string
		want   float64
		hasErr bool
	}{
		{"", -1, false},
		{"0", 0, false},
		{"15", 15, false},
		{"15%", 15, false},
		{" 12.5 % ", 12.5, false},
		{"-1", -1, true},
		{"abc", -1, true},
	}
	for _, tc := range cases {
		got, err := parsePercentFlag(tc.in)
		if (err != nil) != tc.hasErr {
			t.Errorf("parsePercentFlag(%q) err=%v, hasErr=%v", tc.in, err, tc.hasErr)
			continue
		}
		if !tc.hasErr && got != tc.want {
			t.Errorf("parsePercentFlag(%q) = %v; want %v", tc.in, got, tc.want)
		}
	}
}

func TestRunCompare_passAndFailAndJSON(t *testing.T) {
	base := writeTempReport(t, "base.json", &JSONReport{
		AchievedRPS: 100,
		ErrorRate:   0.005,
		LatencyMs:   LatencyReport{Samples: 1000, Mean: 20, P50: 15, P95: 40, P99: 100},
	})
	goodCurr := writeTempReport(t, "good.json", &JSONReport{
		AchievedRPS: 98,
		ErrorRate:   0.006,
		LatencyMs:   LatencyReport{Samples: 1000, Mean: 21, P50: 16, P95: 42, P99: 108},
	})
	badCurr := writeTempReport(t, "bad.json", &JSONReport{
		AchievedRPS: 70,
		ErrorRate:   0.05,
		LatencyMs:   LatencyReport{Samples: 1000, Mean: 50, P50: 30, P95: 90, P99: 200},
	})

	t.Run("within thresholds exits 0 and emits JSON", func(t *testing.T) {
		var code int
		out := captureStdout(t, func() {
			code = runCompare([]string{
				"-output", "json",
				"-max-p99-regression", "15%",
				"-max-rps-drop", "10%",
				"-max-error-delta", "0.01",
				base, goodCurr,
			})
		})
		if code != exitOK {
			t.Fatalf("exit=%d; want %d\n%s", code, exitOK, out)
		}
		var rep CompareReport
		if err := json.Unmarshal([]byte(out), &rep); err != nil {
			t.Fatalf("invalid JSON: %v\n%s", err, out)
		}
		if rep.Checks == nil || !rep.Checks.Passed {
			t.Errorf("expected Checks.Passed=true, got %+v", rep.Checks)
		}
	})

	t.Run("regression exits 1 in text mode", func(t *testing.T) {
		var code int
		out := captureStdout(t, func() {
			code = runCompare([]string{
				"-max-p99-regression", "15%",
				"-max-rps-drop", "10%",
				"-max-error-delta", "0.01",
				base, badCurr,
			})
		})
		if code != exitChecks {
			t.Fatalf("exit=%d; want %d", code, exitChecks)
		}
		if !strings.Contains(out, "=== Compare ===") || !strings.Contains(out, "RESULT: FAIL") {
			t.Errorf("unexpected text output:\n%s", out)
		}
	})

	t.Run("zero samples in current fails latency regression", func(t *testing.T) {
		zeroCurr := writeTempReport(t, "zero.json", &JSONReport{
			AchievedRPS: 0,
			ErrorRate:   1.0,
			LatencyMs:   LatencyReport{Samples: 0},
		})
		var code int
		out := captureStdout(t, func() {
			code = runCompare([]string{"-json", "-max-p95-regression", "20%", base, zeroCurr})
		})
		if code != exitChecks {
			t.Fatalf("exit=%d; want %d", code, exitChecks)
		}
		if !strings.Contains(out, "no successful samples") {
			t.Errorf("expected zero-sample reason in output:\n%s", out)
		}
	})

	t.Run("per-call diff and markdown output", func(t *testing.T) {
		bMulti := writeTempReport(t, "b_multi.json", &JSONReport{
			AchievedRPS: 100,
			LatencyMs:   LatencyReport{Samples: 100, P50: 10, P95: 30, P99: 50},
			PerCall: []CallReport{
				{Name: "list", Method: "GET", URL: "http://x/items", Count: 70, Errors: 0, P95Ms: 20, P99Ms: 35},
				{Name: "create", Method: "POST", URL: "http://x/items", Count: 30, Errors: 1, P95Ms: 40, P99Ms: 60},
			},
		})
		cMulti := writeTempReport(t, "c_multi.json", &JSONReport{
			AchievedRPS: 95,
			LatencyMs:   LatencyReport{Samples: 100, P50: 12, P95: 35, P99: 55},
			PerCall: []CallReport{
				{Name: "list", Method: "GET", URL: "http://x/items", Count: 70, Errors: 0, P95Ms: 22, P99Ms: 38},
				{Name: "create", Method: "POST", URL: "http://x/items", Count: 28, Errors: 3, P95Ms: 52, P99Ms: 75},
			},
		})
		var code int
		md := captureStdout(t, func() {
			code = runCompare([]string{"-output", "markdown", "-max-p99-regression", "20%", bMulti, cMulti})
		})
		if code != exitOK {
			t.Fatalf("markdown exit=%d; want 0\n%s", code, md)
		}
		for _, want := range []string{"## hammer compare — PASS", "### Per Endpoint", "`list`", "`create`", "### Regression Checks"} {
			if !strings.Contains(md, want) {
				t.Errorf("markdown output missing %q:\n%s", want, md)
			}
		}
	})

	t.Run("markdown escapes pipes and backticks in endpoints", func(t *testing.T) {
		rep := &CompareReport{
			BaselinePath: "base|1.json",
			CurrentPath:  "curr`2.json",
			Metrics:      []MetricDelta{makeDelta("p99_ms", "ms", 10, 12)},
			PerCall: []CallDelta{
				{Key: "GET https://api.example.com/q?f=a|b`c", Method: "GET", URL: "https://api.example.com/q?f=a|b`c", BaseP95Ms: 10, CurrP95Ms: 12, HasP95Pct: true, P95DeltaPct: 20},
				{Key: "health", Name: "health", Method: "GET", URL: "https://api.example.com/health", BaseP95Ms: 2, CurrP95Ms: 2, HasP95Pct: true, P95DeltaPct: 0},
			},
		}
		var mdBuf, txtBuf bytes.Buffer
		renderCompareMarkdown(&mdBuf, rep)
		renderCompareText(&txtBuf, rep)
		if !strings.Contains(mdBuf.String(), `a\|b'c`) {
			t.Errorf("markdown did not escape pipe/backtick:\n%s", mdBuf.String())
		}
		if !strings.Contains(txtBuf.String(), "GET https://api.example.com/q?f=a|b`c") {
			t.Errorf("text compare missing long endpoint:\n%s", txtBuf.String())
		}
	})
}

func TestRunCompare_errors(t *testing.T) {
	t.Run("missing args exits usage", func(t *testing.T) {
		if code := runCompare([]string{"only-one.json"}); code != exitUsage {
			t.Errorf("exit=%d; want %d", code, exitUsage)
		}
	})
	t.Run("help exits ok", func(t *testing.T) {
		if code := runCompare([]string{"-h"}); code != exitOK {
			t.Errorf("exit=%d; want %d", code, exitOK)
		}
	})
	t.Run("bad percent flag exits usage", func(t *testing.T) {
		if code := runCompare([]string{"-max-p99-regression", "-5%", "a.json", "b.json"}); code != exitUsage {
			t.Errorf("exit=%d; want %d", code, exitUsage)
		}
		if code := runCompare([]string{"-max-error-delta", "NaN", "a.json", "b.json"}); code != exitUsage {
			t.Errorf("NaN max-error-delta exit=%d; want %d", code, exitUsage)
		}
	})
	t.Run("missing file exits setup", func(t *testing.T) {
		dir := t.TempDir()
		if code := runCompare([]string{filepath.Join(dir, "missing.json"), filepath.Join(dir, "b.json")}); code != exitSetup {
			t.Errorf("exit=%d; want %d", code, exitSetup)
		}
	})
	t.Run("invalid JSON exits setup", func(t *testing.T) {
		dir := t.TempDir()
		bad := filepath.Join(dir, "bad.json")
		if err := os.WriteFile(bad, []byte("{not json"), 0o600); err != nil {
			t.Fatal(err)
		}
		if code := runCompare([]string{bad, bad}); code != exitSetup {
			t.Errorf("exit=%d; want %d", code, exitSetup)
		}
	})
}
