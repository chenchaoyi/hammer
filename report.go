package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/chenchaoyi/hammer/internal/hist"
)

// percentile returns the q-th percentile (q in [0, 1]) from an already-sorted
// slice using the nearest-rank method. Returns 0 if the slice is empty.
func percentile(sorted []float64, q float64) float64 {
	return hist.ExactPercentile(sorted, q)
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
// Rendering from the same snapshot guarantees stdout and -json-out agree.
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
	if r.BytesReceived > 0 && r.DurationSec > 0 {
		fmt.Fprintf(w, "%s  %s  (%.2f MB/s)\n",
			po("Data in:", cDim), po(formatBytes(r.BytesReceived), cFg), r.ThroughputMBps)
	}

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

	if r.TimingMs != nil && (r.TimingMs.TTFBAvgMs > 0 || r.TimingMs.ConnAvgMs > 0 || r.TimingMs.TransferAvgMs > 0) {
		fmt.Fprintf(w, "%s  dns=%.2f  conn=%.2f  tls=%.2f  ttfb=%.2f  transfer=%.2f  (reused=%d)\n",
			po("Timing (avg ms):", cDim),
			r.TimingMs.DNSAvgMs, r.TimingMs.ConnAvgMs, r.TimingMs.TLSAvgMs,
			r.TimingMs.TTFBAvgMs, r.TimingMs.TransferAvgMs, r.TimingMs.ReusedConns)
	}

	// Render a compact ASCII latency histogram only in interactive TTY mode so
	// plain piped/captured output stays minimal and byte-stable.
	if colorOut && len(r.latencyBins) > 1 {
		renderLatencyHistogram(w, r.latencyBins)
	}

	printPerCall(w, r.PerCall)
	printChecks(w, r.Checks)
}

func renderLatencyHistogram(w io.Writer, bins []hist.Bin) {
	var maxCount int64
	for _, b := range bins {
		if b.Count > maxCount {
			maxCount = b.Count
		}
	}
	if maxCount == 0 {
		return
	}
	const maxWidth = 32
	fmt.Fprintln(w)
	fmt.Fprintln(w, po("Latency distribution:", cDim))
	for _, b := range bins {
		width := int((b.Count * maxWidth) / maxCount)
		if b.Count > 0 && width == 0 {
			width = 1
		}
		bar := strings.Repeat("█", width)
		pad := strings.Repeat(" ", maxWidth-width)
		fmt.Fprintf(w, "  %7.2f - %7.2f ms  %s%s %d\n",
			b.LowMs, b.HighMs, po(bar, cCyan), pad, b.Count)
	}
}

func formatBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.2f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.2f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.2f KiB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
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
	Samples int64   `json:"samples"`
	Min     float64 `json:"min"`
	Mean    float64 `json:"mean"`
	P50     float64 `json:"p50"`
	P90     float64 `json:"p90"`
	P95     float64 `json:"p95"`
	P99     float64 `json:"p99"`
	Max     float64 `json:"max"`
}

// TimingReport breaks down average HTTP request phases collected via httptrace.
type TimingReport struct {
	DNSAvgMs      float64 `json:"dns_avg_ms"`
	ConnAvgMs     float64 `json:"conn_avg_ms"`
	TLSAvgMs      float64 `json:"tls_avg_ms"`
	TTFBAvgMs     float64 `json:"ttfb_avg_ms"`
	TransferAvgMs float64 `json:"transfer_avg_ms"`
	ReusedConns   int64   `json:"reused_conns"`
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
	BytesSent        int64          `json:"bytes_sent,omitempty"`
	BytesReceived    int64          `json:"bytes_received,omitempty"`
	ThroughputMBps   float64        `json:"throughput_mb_per_sec,omitempty"`
	StatusCodes      []StatusBucket `json:"status_codes"`
	NetworkErrors    []NetErrBucket `json:"network_errors"`
	ErrorSamples     []ErrorSample  `json:"error_samples,omitempty"`
	LatencyMs        LatencyReport  `json:"latency_ms"`
	TimingMs         *TimingReport  `json:"timing_ms,omitempty"`
	PerCall          []CallReport   `json:"per_call"`
	Checks           *ChecksReport  `json:"checks,omitempty"`

	latencyBins []hist.Bin
}

func avgMs(ns, count int64) float64 {
	if count <= 0 {
		return 0
	}
	return float64(ns) / float64(count) / float64(time.Millisecond)
}

func (c *Counter) buildJSONReport(start, end time.Time, rps int, profilePath string) *JSONReport {
	snap := c.latency.Snapshot()
	var lat LatencyReport
	if snap.Count > 0 {
		lat = LatencyReport{
			Samples: snap.Count,
			Min:     snap.Min,
			Mean:    snap.Mean,
			P50:     snap.P50,
			P90:     snap.P90,
			P95:     snap.P95,
			P99:     snap.P99,
			Max:     snap.Max,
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
		if cs := pc.LatencySnapshot(); cs.Count > 0 {
			cr.P50Ms = cs.P50
			cr.P95Ms = cs.P95
			cr.P99Ms = cs.P99
		}
		calls = append(calls, cr)
	}

	received := c.recvCount.Load()
	errs := c.errCount.Load()
	durSec := 0.0
	if !start.IsZero() && !end.IsZero() && end.After(start) {
		durSec = end.Sub(start).Seconds()
	}
	achieved := 0.0
	if durSec > 0 {
		achieved = float64(received) / durSec
	}
	bytesRecv := c.bytesRecv.Load()
	bytesSent := c.bytesSent.Load()
	mbps := 0.0
	if durSec > 0 && bytesRecv > 0 {
		mbps = float64(bytesRecv) / (1024 * 1024) / durSec
	}

	var timing *TimingReport
	if c.ttfbCount.Load() > 0 || c.connCount.Load() > 0 || c.dnsCount.Load() > 0 || c.transferCount.Load() > 0 {
		timing = &TimingReport{
			DNSAvgMs:      avgMs(c.dnsNs.Load(), c.dnsCount.Load()),
			ConnAvgMs:     avgMs(c.connNs.Load(), c.connCount.Load()),
			TLSAvgMs:      avgMs(c.tlsNs.Load(), c.tlsCount.Load()),
			TTFBAvgMs:     avgMs(c.ttfbNs.Load(), c.ttfbCount.Load()),
			TransferAvgMs: avgMs(c.transferNs.Load(), c.transferCount.Load()),
			ReusedConns:   c.reusedConns.Load(),
		}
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
		BytesSent:        bytesSent,
		BytesReceived:    bytesRecv,
		ThroughputMBps:   mbps,
		StatusCodes:      statuses,
		NetworkErrors:    netErrs,
		ErrorSamples:     c.errorSamplesSnapshot(),
		LatencyMs:        lat,
		TimingMs:         timing,
		PerCall:          calls,
		latencyBins:      snap.Bins,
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
	encErr := encodeJSONReport(f, r)
	closeErr := f.Close()
	if encErr != nil {
		return encErr
	}
	return closeErr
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
		fmt.Fprintf(w, "Sent: %d\nReceived: %d\nErrors: %d\nCanceled: %d\nBytesReceived: %d\n",
			c.sentCount.Load(), c.recvCount.Load(), c.errCount.Load(), c.canceledCount.Load(), c.bytesRecv.Load())
		fmt.Fprintf(w, "\nStatus codes:\n%s", c.statusBreakdownPlain())
		if netErrs := c.netErrBreakdownPlain(); netErrs != "" {
			fmt.Fprintf(w, "\nNetwork errors:\n%s", netErrs)
		}
		fmt.Fprintf(w, "\n==========\n%s", c.profile.Print())
	}
}

// metricsHandler serves Prometheus text exposition format on /metrics.
func metricsHandler(c *Counter) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		fmt.Fprintf(w, "# HELP hammer_requests_sent_total Total HTTP requests dispatched.\n")
		fmt.Fprintf(w, "# TYPE hammer_requests_sent_total counter\n")
		fmt.Fprintf(w, "hammer_requests_sent_total %d\n", c.sentCount.Load())

		fmt.Fprintf(w, "# HELP hammer_requests_received_total Total successful HTTP responses.\n")
		fmt.Fprintf(w, "# TYPE hammer_requests_received_total counter\n")
		fmt.Fprintf(w, "hammer_requests_received_total %d\n", c.recvCount.Load())

		fmt.Fprintf(w, "# HELP hammer_requests_errors_total Total failed requests.\n")
		fmt.Fprintf(w, "# TYPE hammer_requests_errors_total counter\n")
		fmt.Fprintf(w, "hammer_requests_errors_total %d\n", c.errCount.Load())

		fmt.Fprintf(w, "# HELP hammer_requests_canceled_total Total requests canceled at shutdown.\n")
		fmt.Fprintf(w, "# TYPE hammer_requests_canceled_total counter\n")
		fmt.Fprintf(w, "hammer_requests_canceled_total %d\n", c.canceledCount.Load())

		fmt.Fprintf(w, "# HELP hammer_bytes_received_total Total response body bytes received.\n")
		fmt.Fprintf(w, "# TYPE hammer_bytes_received_total counter\n")
		fmt.Fprintf(w, "hammer_bytes_received_total %d\n", c.bytesRecv.Load())

		fmt.Fprintf(w, "# HELP hammer_bytes_sent_total Total request body bytes sent.\n")
		fmt.Fprintf(w, "# TYPE hammer_bytes_sent_total counter\n")
		fmt.Fprintf(w, "hammer_bytes_sent_total %d\n", c.bytesSent.Load())

		fmt.Fprintf(w, "# HELP hammer_status_code_total Responses by HTTP status code.\n")
		fmt.Fprintf(w, "# TYPE hammer_status_code_total counter\n")
		for sc := 100; sc < len(c.statusCounts); sc++ {
			if n := c.statusCounts[sc].Load(); n > 0 {
				fmt.Fprintf(w, "hammer_status_code_total{code=\"%d\"} %d\n", sc, n)
			}
		}

		snap := c.latency.Snapshot()
		if snap.Count > 0 {
			fmt.Fprintf(w, "# HELP hammer_latency_ms Response latency summary in milliseconds.\n")
			fmt.Fprintf(w, "# TYPE hammer_latency_ms summary\n")
			fmt.Fprintf(w, "hammer_latency_ms{quantile=\"0.5\"} %.4f\n", snap.P50)
			fmt.Fprintf(w, "hammer_latency_ms{quantile=\"0.9\"} %.4f\n", snap.P90)
			fmt.Fprintf(w, "hammer_latency_ms{quantile=\"0.95\"} %.4f\n", snap.P95)
			fmt.Fprintf(w, "hammer_latency_ms{quantile=\"0.99\"} %.4f\n", snap.P99)
			fmt.Fprintf(w, "hammer_latency_ms_sum %.4f\n", snap.Mean*float64(snap.Count))
			fmt.Fprintf(w, "hammer_latency_ms_count %d\n", snap.Count)
		}
	}
}
