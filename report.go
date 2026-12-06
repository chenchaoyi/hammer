package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// percentile returns the q-th percentile (q in [0, 1]) from an already-sorted
// slice using the nearest-rank method. Returns 0 if the slice is empty.
func percentile(sorted []float64, q float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	if q < 0 {
		q = 0
	}
	if q > 1 {
		q = 1
	}
	idx := int(q * float64(len(sorted)-1))
	return sorted[idx]
}

func (c *Counter) statusBreakdown() string {
	return c.statusBreakdownWith(po)
}

func (c *Counter) statusBreakdownPlain() string {
	return c.statusBreakdownWith(noColor)
}

type colorFunc func(string, ...string) string

func noColor(s string, _ ...string) string { return s }

func statusColor(sc int) string {
	switch {
	case sc >= 200 && sc < 300:
		return cGreen
	case sc >= 300 && sc < 400:
		return cCyan
	case sc >= 400 && sc < 500:
		return cYellow
	case sc >= 500:
		return cRed
	default:
		return cDim
	}
}

func (c *Counter) statusBreakdownWith(colorize colorFunc) string {
	var b strings.Builder
	any := false
	for sc := 100; sc < len(c.statusCounts); sc++ {
		if n := c.statusCounts[sc].Load(); n > 0 {
			fmt.Fprintf(&b, "  %s: %s\n",
				colorize(strconv.Itoa(sc), statusColor(sc)),
				colorize(strconv.FormatInt(n, 10), cFg))
			any = true
		}
	}
	if !any {
		fmt.Fprintf(&b, "  %s\n", colorize("(none)", cDim))
	}
	return b.String()
}

func (c *Counter) netErrBreakdown() string {
	return c.netErrBreakdownWith(po)
}

func (c *Counter) netErrBreakdownPlain() string {
	return c.netErrBreakdownWith(noColor)
}

func (c *Counter) netErrBreakdownWith(colorize colorFunc) string {
	var b strings.Builder
	any := false
	for cat := netErrCanceled; cat < netErrCategory(len(c.netErrCounts)); cat++ {
		if n := c.netErrCounts[cat].Load(); n > 0 {
			fmt.Fprintf(&b, "  %s\n",
				colorize(fmt.Sprintf("%s: %d", netErrCategoryNames[cat], n), cRed))
			any = true
		}
	}
	if !any {
		return ""
	}
	return b.String()
}

// report writes the human-readable summary to w. checks may be nil when no
// SLO thresholds were configured.
func (c *Counter) report(w io.Writer, checks *ChecksReport) {
	r := c.buildJSONReport(time.Time{}, time.Time{}, 0, "")
	r.Checks = checks
	renderTextReport(w, r, c.slowThreshold)
}

// renderTextReport formats an already-built JSONReport as human-readable text.
// Rendering from the same snapshot guarantees stdout and -json-out agree and
// avoids sorting the latency slice twice.
func renderTextReport(w io.Writer, r *JSONReport, slowThreshold time.Duration) {
	fmt.Fprintln(w)
	fmt.Fprintln(w, po("=== Summary ===", cOrange, cBold))
	if r.DurationSec > 0 {
		fmt.Fprintf(w, "%s %s\n", po("Duration:", cDim), po(fmt.Sprintf("%.2fs", r.DurationSec), cFg))
		fmt.Fprintf(w, "%s      %s\n", po("RPS:", cDim), po(fmt.Sprintf("%.2f", r.AchievedRPS), cCyan, cBold))
	}
	fmt.Fprintf(w, "%s     %s\n", po("Sent:", cDim), po(strconv.FormatInt(r.Sent, 10), cFg))
	fmt.Fprintf(w, "%s %s\n", po("Received:", cDim), po(strconv.FormatInt(r.Received, 10), cFg))
	errColor := cGreen
	if r.Errors > 0 {
		errColor = cRed
	}
	if r.Errors > 0 && r.Received+r.Errors > 0 {
		fmt.Fprintf(w, "%s   %s  (%.2f%%)\n",
			po("Errors:", cDim), po(strconv.FormatInt(r.Errors, 10), errColor), r.ErrorRate*100)
	} else {
		fmt.Fprintf(w, "%s   %s\n", po("Errors:", cDim), po(strconv.FormatInt(r.Errors, 10), errColor))
	}
	if r.Canceled > 0 {
		fmt.Fprintf(w, "%s %s  (in-flight at shutdown)\n",
			po("Canceled:", cDim), po(strconv.FormatInt(r.Canceled, 10), cFg))
	}
	slowColor := cGreen
	if r.Slow > 0 {
		slowColor = cYellow
	}
	fmt.Fprintf(w, "%s     %s  (> %s)\n",
		po("Slow:", cDim), po(strconv.FormatInt(r.Slow, 10), slowColor), slowThreshold)

	fmt.Fprintln(w)
	fmt.Fprintln(w, po("Status codes:", cYelHi, cBold))
	if len(r.StatusCodes) == 0 {
		fmt.Fprintf(w, "  %s\n", po("(none)", cDim))
	} else {
		for _, sc := range r.StatusCodes {
			fmt.Fprintf(w, "  %s: %s\n",
				po(strconv.Itoa(sc.Code), statusColor(sc.Code)),
				po(strconv.FormatInt(sc.Count, 10), cFg))
		}
	}

	if len(r.NetworkErrors) > 0 {
		fmt.Fprintln(w)
		fmt.Fprintln(w, po("Network errors:", cYelHi, cBold))
		for _, ne := range r.NetworkErrors {
			fmt.Fprintf(w, "  %s\n", po(fmt.Sprintf("%s: %d", ne.Category, ne.Count), cRed))
		}
	}

	if len(r.ErrorSamples) > 0 {
		fmt.Fprintln(w)
		fmt.Fprintln(w, po("Error samples:", cYelHi, cBold))
		for _, es := range r.ErrorSamples {
			fmt.Fprintf(w, "  %s %s %s\n",
				po(fmt.Sprintf("[%s x%d]", es.Category, es.Count), cRed),
				po("-", cDim),
				es.Message)
		}
	}

	if r.LatencyMs.Samples == 0 {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "No successful samples; latency stats unavailable.")
		if len(r.PerCall) > 0 {
			printPerCall(w, r.PerCall)
		}
		printChecks(w, r.Checks)
		return
	}
	fmt.Fprintln(w)
	fmt.Fprintf(w, "%s  min=%s  mean=%s  p50=%s  p90=%s  p95=%s  p99=%s  max=%s\n",
		po("Latency (ms):", cCyan),
		po(fmt.Sprintf("%.2f", r.LatencyMs.Min), cFg, cBold),
		po(fmt.Sprintf("%.2f", r.LatencyMs.Mean), cFg, cBold),
		po(fmt.Sprintf("%.2f", r.LatencyMs.P50), cFg, cBold),
		po(fmt.Sprintf("%.2f", r.LatencyMs.P90), cFg, cBold),
		po(fmt.Sprintf("%.2f", r.LatencyMs.P95), cFg, cBold),
		po(fmt.Sprintf("%.2f", r.LatencyMs.P99), cFg, cBold),
		po(fmt.Sprintf("%.2f", r.LatencyMs.Max), cFg, cBold))

	printPerCall(w, r.PerCall)
	printChecks(w, r.Checks)
}

func printPerCall(w io.Writer, calls []CallReport) {
	fmt.Fprintln(w)
	fmt.Fprintln(w, po("--- Per call ---", cDim))
	for _, pc := range calls {
		label := fmt.Sprintf("%s %s", pc.Method, pc.URL)
		if pc.Name != "" {
			label = fmt.Sprintf("%s (%s)", pc.Name, label)
		}
		fmt.Fprintf(w, "API: %s\n", label)
		if pc.Errors > 0 {
			fmt.Fprintf(w, "Total Call: %d  Errors: %s\n", pc.Count, po(strconv.FormatInt(pc.Errors, 10), cRed))
		} else {
			fmt.Fprintf(w, "Total Call: %d\n", pc.Count)
		}
		if pc.P95Ms > 0 || pc.P99Ms > 0 {
			fmt.Fprintf(w, "Avg RT: %.4fs  (p50=%.2fms p95=%.2fms p99=%.2fms)\n",
				pc.AvgRTSec, pc.P50Ms, pc.P95Ms, pc.P99Ms)
		} else {
			fmt.Fprintf(w, "Avg RT: %.4fs\n", pc.AvgRTSec)
		}
		fmt.Fprintln(w, "+++++++")
	}
}

// printChecks renders the SLO threshold results, if any were configured.
func printChecks(w io.Writer, checks *ChecksReport) {
	if checks == nil || len(checks.Results) == 0 {
		return
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, po("=== Checks ===", cOrange, cBold))
	for _, r := range checks.Results {
		status := "PASS"
		statusColor := cGreen
		cmp := "<="
		if !r.OK {
			status = "FAIL"
			statusColor = cRed
			cmp = ">"
		}
		if r.Reason != "" {
			fmt.Fprintf(w, "  %-12s %s (limit %.4g %s)  %s\n",
				r.Name, r.Reason, r.Limit, r.Unit, po(status, statusColor))
		} else {
			fmt.Fprintf(w, "  %-12s %.4g %s %.4g %s  %s\n",
				r.Name, r.Actual, cmp, r.Limit, r.Unit, po(status, statusColor))
		}
	}
	verdict := "PASS"
	verdictColor := cGreen
	if !checks.Passed {
		verdict = "FAIL"
		verdictColor = cRed
	}
	fmt.Fprintf(w, "RESULT: %s\n", po(verdict, verdictColor, cBold))
}

// --- JSON report --------------------------------------------------------

type LatencyReport struct {
	Samples int     `json:"samples"`
	Min     float64 `json:"min"`
	Mean    float64 `json:"mean"`
	P50     float64 `json:"p50"`
	P90     float64 `json:"p90"`
	P95     float64 `json:"p95"`
	P99     float64 `json:"p99"`
	Max     float64 `json:"max"`
}

type StatusBucket struct {
	Code  int   `json:"code"`
	Count int64 `json:"count"`
}

type NetErrBucket struct {
	Category string `json:"category"`
	Count    int64  `json:"count"`
}

type CallReport struct {
	Name     string  `json:"name,omitempty"`
	Method   string  `json:"method"`
	URL      string  `json:"url"`
	Count    int64   `json:"count"`
	Errors   int64   `json:"errors"`
	AvgRTSec float64 `json:"avg_rt_sec"`
	P50Ms    float64 `json:"p50_ms,omitempty"`
	P95Ms    float64 `json:"p95_ms,omitempty"`
	P99Ms    float64 `json:"p99_ms,omitempty"`
}

// CheckResult is the outcome of evaluating one SLO threshold.
type CheckResult struct {
	Name   string  `json:"name"`
	Limit  float64 `json:"limit"`
	Actual float64 `json:"actual"`
	Unit   string  `json:"unit"`
	OK     bool    `json:"ok"`
	Reason string  `json:"reason,omitempty"`
}

// ChecksReport aggregates every configured SLO threshold and the overall
// pass/fail verdict that drives hammer's exit code.
type ChecksReport struct {
	Passed  bool          `json:"passed"`
	Results []CheckResult `json:"results"`
}

type JSONReport struct {
	StartTime        time.Time      `json:"start_time"`
	EndTime          time.Time      `json:"end_time"`
	DurationSec      float64        `json:"duration_sec"`
	TargetRPS        int            `json:"target_rps"`
	AchievedRPS      float64        `json:"achieved_rps"`
	Profile          string         `json:"profile"`
	Sent             int64          `json:"sent"`
	Received         int64          `json:"received"`
	Errors           int64          `json:"errors"`
	Canceled         int64          `json:"canceled"`
	Slow             int64          `json:"slow"`
	ErrorRate        float64        `json:"error_rate"`
	SlowThresholdSec float64        `json:"slow_threshold_sec"`
	StatusCodes      []StatusBucket `json:"status_codes"`
	NetworkErrors    []NetErrBucket `json:"network_errors"`
	ErrorSamples     []ErrorSample  `json:"error_samples,omitempty"`
	LatencyMs        LatencyReport  `json:"latency_ms"`
	PerCall          []CallReport   `json:"per_call"`
	Checks           *ChecksReport  `json:"checks,omitempty"`
}

func (c *Counter) buildJSONReport(start, end time.Time, rps int, profilePath string) *JSONReport {
	c.latMu.Lock()
	samples := append([]float64(nil), c.latMs...)
	c.latMu.Unlock()
	sort.Float64s(samples)

	var lat LatencyReport
	if n := len(samples); n > 0 {
		var sum float64
		for _, v := range samples {
			sum += v
		}
		lat = LatencyReport{
			Samples: n,
			Min:     samples[0],
			Mean:    sum / float64(n),
			P50:     percentile(samples, 0.50),
			P90:     percentile(samples, 0.90),
			P95:     percentile(samples, 0.95),
			P99:     percentile(samples, 0.99),
			Max:     samples[n-1],
		}
	}

	statuses := make([]StatusBucket, 0)
	for sc := 100; sc < len(c.statusCounts); sc++ {
		if n := c.statusCounts[sc].Load(); n > 0 {
			statuses = append(statuses, StatusBucket{Code: sc, Count: n})
		}
	}

	netErrs := make([]NetErrBucket, 0)
	for cat := netErrCanceled; cat < netErrCategory(len(c.netErrCounts)); cat++ {
		if n := c.netErrCounts[cat].Load(); n > 0 {
			netErrs = append(netErrs, NetErrBucket{Category: netErrCategoryNames[cat], Count: n})
		}
	}

	calls := make([]CallReport, 0, len(c.profile.Calls()))
	for _, pc := range c.profile.Calls() {
		n := pc.Count()
		var avg float64
		if n > 0 {
			avg = float64(pc.TotalTimeNs()) / float64(n) / 1e9
		}
		cr := CallReport{
			Name:     pc.Name,
			Method:   pc.Method,
			URL:      pc.URL,
			Count:    n,
			Errors:   pc.Errors(),
			AvgRTSec: avg,
		}
		if callLats := pc.LatenciesMs(); len(callLats) > 0 {
			sort.Float64s(callLats)
			cr.P50Ms = percentile(callLats, 0.50)
			cr.P95Ms = percentile(callLats, 0.95)
			cr.P99Ms = percentile(callLats, 0.99)
		}
		calls = append(calls, cr)
	}

	received := c.recvCount.Load()
	errs := c.errCount.Load()
	durSec := end.Sub(start).Seconds()
	achieved := 0.0
	if durSec > 0 {
		achieved = float64(received) / durSec
	}

	return &JSONReport{
		StartTime:        start,
		EndTime:          end,
		DurationSec:      durSec,
		TargetRPS:        rps,
		AchievedRPS:      achieved,
		Profile:          profilePath,
		Sent:             c.sentCount.Load(),
		Received:         received,
		Errors:           errs,
		Canceled:         c.canceledCount.Load(),
		Slow:             c.slowCount.Load(),
		ErrorRate:        errorRate(received, errs),
		SlowThresholdSec: c.slowThreshold.Seconds(),
		StatusCodes:      statuses,
		NetworkErrors:    netErrs,
		ErrorSamples:     c.errorSamplesSnapshot(),
		LatencyMs:        lat,
		PerCall:          calls,
	}
}

// errorRate is errors / (errors + received). It returns 0 when nothing was
// completed, so an idle run never looks like a failure.
func errorRate(received, errors int64) float64 {
	denom := received + errors
	if denom == 0 {
		return 0
	}
	return float64(errors) / float64(denom)
}

func encodeJSONReport(w io.Writer, r *JSONReport) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(r)
}

func writeJSONReport(path string, r *JSONReport) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return encodeJSONReport(f, r)
}

// statsHandler serves live runtime counters as plain text by default, or JSON
// when ?format=json or Accept: application/json is requested.
func statsHandler(c *Counter, startTime func() time.Time, rps int, profileLabel string) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		wantJSON := strings.EqualFold(req.URL.Query().Get("format"), "json") ||
			strings.Contains(req.Header.Get("Accept"), "application/json")
		if wantJSON {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			rep := c.buildJSONReport(startTime(), time.Now(), rps, profileLabel)
			_ = encodeJSONReport(w, rep)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintf(w, "Sent: %d\nReceived: %d\nErrors: %d\nCanceled: %d\n",
			c.sentCount.Load(), c.recvCount.Load(), c.errCount.Load(), c.canceledCount.Load())
		fmt.Fprintf(w, "\nStatus codes:\n%s", c.statusBreakdownPlain())
		if netErrs := c.netErrBreakdownPlain(); netErrs != "" {
			fmt.Fprintf(w, "\nNetwork errors:\n%s", netErrs)
		}
		fmt.Fprintf(w, "\n==========\n%s", c.profile.Print())
	}
}
