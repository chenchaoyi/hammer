package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"time"
)

// thresholds holds the optional SLO limits an agent can assert on. A zero
// duration (or negative rate) means "not configured".
type thresholds struct {
	maxErrorRate float64       // <0 disables
	maxP50       time.Duration // 0 disables
	maxP95       time.Duration
	maxP99       time.Duration
}

func (t thresholds) configured() bool {
	return t.maxErrorRate >= 0 || t.maxP50 > 0 || t.maxP95 > 0 || t.maxP99 > 0
}

// evaluate compares a finished run against the configured thresholds and
// returns a ChecksReport, or nil when no thresholds were set.
func (t thresholds) evaluate(r *JSONReport) *ChecksReport {
	if !t.configured() {
		return nil
	}
	cr := &ChecksReport{Passed: true}
	add := func(name string, limit, actual float64, unit string) {
		ok := actual <= limit
		if !ok {
			cr.Passed = false
		}
		cr.Results = append(cr.Results, CheckResult{
			Name: name, Limit: limit, Actual: actual, Unit: unit, OK: ok,
		})
	}
	addLatency := func(name string, limit time.Duration, actual float64) {
		limitMs := float64(limit) / float64(time.Millisecond)
		if r.LatencyMs.Samples == 0 {
			cr.Passed = false
			cr.Results = append(cr.Results, CheckResult{
				Name:   name,
				Limit:  limitMs,
				Actual: 0,
				Unit:   "ms",
				OK:     false,
				Reason: "no successful samples",
			})
			return
		}
		add(name, limitMs, actual, "ms")
	}
	if t.maxErrorRate >= 0 {
		add("error_rate", t.maxErrorRate, r.ErrorRate, "")
	}
	if t.maxP50 > 0 {
		addLatency("p50_ms", t.maxP50, r.LatencyMs.P50)
	}
	if t.maxP95 > 0 {
		addLatency("p95_ms", t.maxP95, r.LatencyMs.P95)
	}
	if t.maxP99 > 0 {
		addLatency("p99_ms", t.maxP99, r.LatencyMs.P99)
	}
	return cr
}

// --- `hammer compare` subcommand -----------------------------------------

type MetricDelta struct {
	Name       string  `json:"name"`
	Unit       string  `json:"unit,omitempty"`
	Baseline   float64 `json:"baseline"`
	Current    float64 `json:"current"`
	Delta      float64 `json:"delta"`
	DeltaPct   float64 `json:"delta_pct,omitempty"`
	HasPctBase bool    `json:"has_pct_base"`
}

type CompareReport struct {
	BaselinePath string        `json:"baseline"`
	CurrentPath  string        `json:"current"`
	Metrics      []MetricDelta `json:"metrics"`
	Checks       *ChecksReport `json:"checks,omitempty"`
}

type compareThresholds struct {
	maxP50RegressionPct float64 // <0 disables
	maxP95RegressionPct float64
	maxP99RegressionPct float64
	maxRPSDropPct       float64
	maxErrorDelta       float64 // <0 disables; absolute error_rate delta
}

func (t compareThresholds) configured() bool {
	return t.maxP50RegressionPct >= 0 || t.maxP95RegressionPct >= 0 ||
		t.maxP99RegressionPct >= 0 || t.maxRPSDropPct >= 0 || t.maxErrorDelta >= 0
}

func parsePercentFlag(raw string) (float64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return -1, nil
	}
	s = strings.TrimSuffix(s, "%")
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return -1, fmt.Errorf("must be a non-negative percentage (e.g. 15 or 15%%), got %q", raw)
	}
	return v, nil
}

func runCompare(args []string) int {
	fs := flag.NewFlagSet("compare", flag.ContinueOnError)
	output := fs.String("output", "text", "output format: text or json")
	asJSON := fs.Bool("json", false, "emit comparison as JSON to stdout (alias for -output json)")
	maxP50Reg := fs.String("max-p50-regression", "", "fail (exit 1) if p50 latency regressed by more than this percent (e.g. 15%)")
	maxP95Reg := fs.String("max-p95-regression", "", "fail (exit 1) if p95 latency regressed by more than this percent (e.g. 15%)")
	maxP99Reg := fs.String("max-p99-regression", "", "fail (exit 1) if p99 latency regressed by more than this percent (e.g. 15%)")
	maxRPSDrop := fs.String("max-rps-drop", "", "fail (exit 1) if achieved RPS dropped by more than this percent (e.g. 10%)")
	maxErrDelta := fs.Float64("max-error-delta", -1, "fail (exit 1) if error_rate increased by more than this fraction [0,1]; -1 disables")

	fs.Usage = func() {
		fmt.Fprint(fs.Output(), `hammer compare — diff two JSON reports and assert regression thresholds

Usage:
  hammer compare [options] <baseline.json> <current.json>

Exit codes: 0 ok · 1 regression detected · 2 usage error · 3 file/parse error

Examples:
  hammer compare baseline.json current.json
  hammer compare -max-p99-regression 15% -max-error-delta 0.01 -output json base.json curr.json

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
	switch *output {
	case "text", "json":
	default:
		fmt.Fprintf(os.Stderr, "Error: -output must be \"text\" or \"json\", got %q\n", *output)
		return exitUsage
	}
	wantJSON := *asJSON || *output == "json"

	if fs.NArg() != 2 {
		fmt.Fprintln(os.Stderr, "Error: expected exactly two report paths: <baseline.json> <current.json>")
		fs.Usage()
		return exitUsage
	}

	p50Pct, err := parsePercentFlag(*maxP50Reg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: -max-p50-regression: %v\n", err)
		return exitUsage
	}
	p95Pct, err := parsePercentFlag(*maxP95Reg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: -max-p95-regression: %v\n", err)
		return exitUsage
	}
	p99Pct, err := parsePercentFlag(*maxP99Reg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: -max-p99-regression: %v\n", err)
		return exitUsage
	}
	rpsDropPct, err := parsePercentFlag(*maxRPSDrop)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: -max-rps-drop: %v\n", err)
		return exitUsage
	}
	if *maxErrDelta > 1 || (*maxErrDelta < 0 && *maxErrDelta != -1) {
		fmt.Fprintln(os.Stderr, "Error: -max-error-delta must be in [0,1] (or -1 to disable)")
		return exitUsage
	}

	basePath, currPath := fs.Arg(0), fs.Arg(1)
	baseRep, err := readJSONReport(basePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: read baseline %s: %v\n", basePath, err)
		return exitSetup
	}
	currRep, err := readJSONReport(currPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: read current %s: %v\n", currPath, err)
		return exitSetup
	}

	colorOut = colorEnabled(os.Stdout) && !wantJSON

	thr := compareThresholds{
		maxP50RegressionPct: p50Pct,
		maxP95RegressionPct: p95Pct,
		maxP99RegressionPct: p99Pct,
		maxRPSDropPct:       rpsDropPct,
		maxErrorDelta:       *maxErrDelta,
	}
	comp := buildCompareReport(basePath, currPath, baseRep, currRep, thr)

	if wantJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(comp); err != nil {
			fmt.Fprintf(os.Stderr, "Error: encode compare report: %v\n", err)
			return exitSetup
		}
	} else {
		renderCompareText(os.Stdout, comp)
	}

	if comp.Checks != nil && !comp.Checks.Passed {
		return exitChecks
	}
	return exitOK
}

func readJSONReport(path string) (*JSONReport, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var rep JSONReport
	if err := json.Unmarshal(data, &rep); err != nil {
		return nil, err
	}
	return &rep, nil
}

func makeDelta(name, unit string, base, curr float64) MetricDelta {
	d := MetricDelta{
		Name:     name,
		Unit:     unit,
		Baseline: base,
		Current:  curr,
		Delta:    curr - base,
	}
	if base > 0 {
		d.HasPctBase = true
		d.DeltaPct = ((curr - base) / base) * 100
	}
	return d
}

func buildCompareReport(basePath, currPath string, base, curr *JSONReport, thr compareThresholds) *CompareReport {
	metrics := []MetricDelta{
		makeDelta("achieved_rps", "rps", base.AchievedRPS, curr.AchievedRPS),
		makeDelta("error_rate", "", base.ErrorRate, curr.ErrorRate),
		makeDelta("p50_ms", "ms", base.LatencyMs.P50, curr.LatencyMs.P50),
		makeDelta("p95_ms", "ms", base.LatencyMs.P95, curr.LatencyMs.P95),
		makeDelta("p99_ms", "ms", base.LatencyMs.P99, curr.LatencyMs.P99),
		makeDelta("mean_ms", "ms", base.LatencyMs.Mean, curr.LatencyMs.Mean),
	}

	rep := &CompareReport{
		BaselinePath: basePath,
		CurrentPath:  currPath,
		Metrics:      metrics,
	}
	if !thr.configured() {
		return rep
	}

	cr := &ChecksReport{Passed: true}
	checkLatencyReg := func(name string, limitPct float64, baseVal, currVal float64) {
		if curr.LatencyMs.Samples == 0 {
			cr.Passed = false
			cr.Results = append(cr.Results, CheckResult{
				Name:   name,
				Limit:  limitPct,
				Actual: 0,
				Unit:   "%",
				OK:     false,
				Reason: "current report has no successful samples",
			})
			return
		}
		if base.LatencyMs.Samples == 0 || baseVal <= 0 {
			cr.Passed = false
			cr.Results = append(cr.Results, CheckResult{
				Name:   name,
				Limit:  limitPct,
				Actual: 0,
				Unit:   "%",
				OK:     false,
				Reason: "baseline has no positive latency value",
			})
			return
		}
		regPct := ((currVal - baseVal) / baseVal) * 100
		ok := regPct <= limitPct
		if !ok {
			cr.Passed = false
		}
		cr.Results = append(cr.Results, CheckResult{
			Name: name, Limit: limitPct, Actual: regPct, Unit: "%", OK: ok,
		})
	}

	if thr.maxP50RegressionPct >= 0 {
		checkLatencyReg("p50_regression", thr.maxP50RegressionPct, base.LatencyMs.P50, curr.LatencyMs.P50)
	}
	if thr.maxP95RegressionPct >= 0 {
		checkLatencyReg("p95_regression", thr.maxP95RegressionPct, base.LatencyMs.P95, curr.LatencyMs.P95)
	}
	if thr.maxP99RegressionPct >= 0 {
		checkLatencyReg("p99_regression", thr.maxP99RegressionPct, base.LatencyMs.P99, curr.LatencyMs.P99)
	}
	if thr.maxRPSDropPct >= 0 {
		if base.AchievedRPS <= 0 {
			cr.Passed = false
			cr.Results = append(cr.Results, CheckResult{
				Name:   "rps_drop",
				Limit:  thr.maxRPSDropPct,
				Actual: 0,
				Unit:   "%",
				OK:     false,
				Reason: "baseline has no positive achieved_rps",
			})
		} else {
			dropPct := ((base.AchievedRPS - curr.AchievedRPS) / base.AchievedRPS) * 100
			ok := dropPct <= thr.maxRPSDropPct
			if !ok {
				cr.Passed = false
			}
			cr.Results = append(cr.Results, CheckResult{
				Name: "rps_drop", Limit: thr.maxRPSDropPct, Actual: dropPct, Unit: "%", OK: ok,
			})
		}
	}
	if thr.maxErrorDelta >= 0 {
		delta := curr.ErrorRate - base.ErrorRate
		ok := delta <= thr.maxErrorDelta
		if !ok {
			cr.Passed = false
		}
		cr.Results = append(cr.Results, CheckResult{
			Name: "error_delta", Limit: thr.maxErrorDelta, Actual: delta, Unit: "", OK: ok,
		})
	}

	rep.Checks = cr
	return rep
}

func renderCompareText(w io.Writer, rep *CompareReport) {
	fmt.Fprintln(w, po("=== Compare ===", cOrange, cBold))
	fmt.Fprintf(w, "%s %s\n", po("Baseline:", cDim), rep.BaselinePath)
	fmt.Fprintf(w, "%s  %s\n\n", po("Current:", cDim), rep.CurrentPath)

	fmt.Fprintf(w, "  %-14s %12s %12s %14s %10s\n",
		po("Metric", cDim), po("Baseline", cDim), po("Current", cDim), po("Delta", cDim), po("Change", cDim))
	for _, m := range rep.Metrics {
		pct := "n/a"
		if m.HasPctBase {
			pct = fmt.Sprintf("%+.2f%%", m.DeltaPct)
		}
		fmt.Fprintf(w, "  %-14s %12.4g %12.4g %+14.4g %10s\n",
			m.Name, m.Baseline, m.Current, m.Delta, pct)
	}
	printChecks(w, rep.Checks)
}
