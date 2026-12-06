package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chenchaoyi/hammer/internal/hist"
	"github.com/chenchaoyi/hammer/profile"
)

// netErrCategory names every kind of transport-layer or assertion failure we recognize.
type netErrCategory int

const (
	netErrNone netErrCategory = iota
	netErrCanceled
	netErrTimeout
	netErrDNS
	netErrConn
	netErrTLS
	netErrAssertion
	netErrOther
)

var netErrCategoryNames = [...]string{
	netErrNone:      "none",
	netErrCanceled:  "canceled",
	netErrTimeout:   "timeout",
	netErrDNS:       "dns",
	netErrConn:      "conn",
	netErrTLS:       "tls",
	netErrAssertion: "assertion",
	netErrOther:     "other",
}

const (
	maxErrorSamples   = 5
	maxInspectBodyLen = 1 << 20 // 1 MiB cap when inspecting body for assertions
)

// ErrorSample captures a deduplicated representative failure message and how
// many times it was observed during the run.
type ErrorSample struct {
	Category string `json:"category"`
	Message  string `json:"message"`
	Count    int64  `json:"count"`
}

func classifyErr(err error) netErrCategory {
	if err == nil {
		return netErrNone
	}
	if errors.Is(err, context.Canceled) {
		return netErrCanceled
	}
	var ue *url.Error
	if errors.As(err, &ue) && ue.Timeout() {
		return netErrTimeout
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return netErrTimeout
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return netErrDNS
	}
	msg := err.Error()
	if strings.Contains(msg, "x509") || strings.Contains(msg, "tls:") {
		return netErrTLS
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return netErrConn
	}
	return netErrOther
}

// transportOptions configures the HTTP client/transport layer.
type transportOptions struct {
	proxyURL         string
	insecureTLS      bool
	http1Only        bool
	disableKeepAlive bool
	certFile         string
	keyFile          string
	caCertFile       string
}

type Counter struct {
	sentCount     atomic.Int64
	recvCount     atomic.Int64 // 2xx/3xx or extra-OK responses (passing assertions)
	errCount      atomic.Int64 // network errors + non-OK status codes + assertion failures
	canceledCount atomic.Int64 // requests canceled (usually shutdown); not in errCount
	slowCount     atomic.Int64
	totalTimeNs   atomic.Int64
	bytesSent     atomic.Int64
	bytesRecv     atomic.Int64

	// httptrace phase timing accumulators (nanoseconds + sample counts).
	dnsNs         atomic.Int64
	dnsCount      atomic.Int64
	connNs        atomic.Int64
	connCount     atomic.Int64
	tlsNs         atomic.Int64
	tlsCount      atomic.Int64
	ttfbNs        atomic.Int64
	ttfbCount     atomic.Int64
	transferNs    atomic.Int64
	transferCount atomic.Int64
	reusedConns   atomic.Int64

	lastSent int64
	lastRecv int64

	slowThreshold time.Duration
	extraOKCodes  map[int]bool

	// Per–HTTP-status-code histogram (indices 100-599).
	statusCounts [600]atomic.Int64
	// Per-category network/assertion-error histogram.
	netErrCounts [len(netErrCategoryNames)]atomic.Int64

	errSampleMu sync.Mutex
	errSamples  map[string]*ErrorSample

	latency *hist.Tracker

	client  *http.Client
	profile *profile.Profile
	debug   bool
	quiet   bool // suppress per-response "Slow response" lines
}

func newCounter(p *profile.Profile, timeout, slow time.Duration, proxyURL string, insecureTLS, debug bool, extraOK map[int]bool) (*Counter, error) {
	return newCounterWithOptions(p, timeout, slow, transportOptions{
		proxyURL:    proxyURL,
		insecureTLS: insecureTLS,
	}, debug, extraOK)
}

func newCounterWithOptions(p *profile.Profile, timeout, slow time.Duration, opts transportOptions, debug bool, extraOK map[int]bool) (*Counter, error) {
	tlsCfg := &tls.Config{InsecureSkipVerify: opts.insecureTLS}
	if opts.certFile != "" || opts.keyFile != "" {
		if opts.certFile == "" || opts.keyFile == "" {
			return nil, fmt.Errorf("both -cert and -key are required for client TLS authentication")
		}
		cert, err := tls.LoadX509KeyPair(opts.certFile, opts.keyFile)
		if err != nil {
			return nil, fmt.Errorf("load client cert/key: %w", err)
		}
		tlsCfg.Certificates = []tls.Certificate{cert}
	}
	if opts.caCertFile != "" {
		pemData, err := os.ReadFile(opts.caCertFile)
		if err != nil {
			return nil, fmt.Errorf("read -cacert %s: %w", opts.caCertFile, err)
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pemData) {
			return nil, fmt.Errorf("no valid PEM certificates found in %s", opts.caCertFile)
		}
		tlsCfg.RootCAs = pool
	}

	tr := &http.Transport{
		DisableKeepAlives:   opts.disableKeepAlive,
		ForceAttemptHTTP2:   !opts.http1Only,
		MaxIdleConns:        4096,
		MaxIdleConnsPerHost: 1024,
		IdleConnTimeout:     90 * time.Second,
		TLSClientConfig:     tlsCfg,
	}
	if opts.http1Only {
		// Explicitly disable HTTP/2 ALPN negotiation.
		tr.TLSNextProto = make(map[string]func(string, *tls.Conn) http.RoundTripper)
	}
	if opts.proxyURL != "" {
		u, err := url.Parse(opts.proxyURL)
		if err != nil {
			return nil, fmt.Errorf("parse proxy: %w", err)
		}
		tr.Proxy = http.ProxyURL(u)
	}
	return &Counter{
		client:        &http.Client{Transport: tr, Timeout: timeout},
		profile:       p,
		slowThreshold: slow,
		extraOKCodes:  extraOK,
		latency:       hist.New(),
		debug:         debug,
	}, nil
}

// disableRedirects configures the HTTP client to return 3xx responses directly
// instead of following Location headers.
func (c *Counter) disableRedirects() {
	c.client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
}

func (c *Counter) isOK(statusCode int) bool {
	if statusCode >= 200 && statusCode < 400 {
		return true
	}
	return c.extraOKCodes[statusCode]
}

func (c *Counter) recordErrorSample(cat netErrCategory, msg string) {
	if cat == netErrCanceled || msg == "" {
		return
	}
	if len(msg) > 200 {
		msg = msg[:200] + "..."
	}
	catName := netErrCategoryNames[cat]
	key := catName + "\x00" + msg

	c.errSampleMu.Lock()
	defer c.errSampleMu.Unlock()
	if c.errSamples == nil {
		c.errSamples = make(map[string]*ErrorSample, maxErrorSamples)
	}
	if s, ok := c.errSamples[key]; ok {
		s.Count++
		return
	}
	if len(c.errSamples) >= maxErrorSamples {
		return
	}
	c.errSamples[key] = &ErrorSample{
		Category: catName,
		Message:  msg,
		Count:    1,
	}
}

func (c *Counter) errorSamplesSnapshot() []ErrorSample {
	c.errSampleMu.Lock()
	defer c.errSampleMu.Unlock()
	if len(c.errSamples) == 0 {
		return nil
	}
	out := make([]ErrorSample, 0, len(c.errSamples))
	for _, s := range c.errSamples {
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		if out[i].Category != out[j].Category {
			return out[i].Category < out[j].Category
		}
		return out[i].Message < out[j].Message
	})
	return out
}

func (c *Counter) hammer(ctx context.Context) {
	c.hammerRequest(ctx, true)
}

func (c *Counter) hammerRequest(ctx context.Context, record bool) {
	if record {
		c.sentCount.Add(1)
	}

	call := c.profile.NextCall()
	method, ctype := call.Method, call.Type

	row := c.profile.NextDataRow()
	u, body, hdrList, err := call.RenderRequest(row)
	if err != nil {
		if record {
			c.errCount.Add(1)
			c.netErrCounts[netErrOther].Add(1)
			call.RecordError()
			c.recordErrorSample(netErrOther, err.Error())
		}
		if c.debug {
			log.Printf("render template for %s %s: %v", method, call.URL, err)
		}
		return
	}

	var reqBody io.Reader
	if body != "" {
		reqBody = strings.NewReader(body)
	}
	reqCtx := ctx
	var (
		dnsStartNs, dnsDurNs    atomic.Int64
		connStartNs, connDurNs  atomic.Int64
		tlsStartNs, tlsDurNs    atomic.Int64
		wroteReqNs, firstByteNs atomic.Int64
		ttfbDurNs               atomic.Int64
		reused                  atomic.Bool
	)
	if record {
		trace := &httptrace.ClientTrace{
			DNSStart: func(httptrace.DNSStartInfo) {
				dnsStartNs.Store(time.Now().UnixNano())
			},
			DNSDone: func(httptrace.DNSDoneInfo) {
				if s := dnsStartNs.Load(); s > 0 {
					if d := time.Now().UnixNano() - s; d > 0 {
						dnsDurNs.Add(d)
					}
				}
			},
			ConnectStart: func(_, _ string) {
				connStartNs.Store(time.Now().UnixNano())
			},
			ConnectDone: func(_, _ string, err error) {
				if err == nil {
					if s := connStartNs.Load(); s > 0 {
						if d := time.Now().UnixNano() - s; d > 0 {
							connDurNs.Add(d)
						}
					}
				}
			},
			TLSHandshakeStart: func() {
				tlsStartNs.Store(time.Now().UnixNano())
			},
			TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
				if err == nil {
					if s := tlsStartNs.Load(); s > 0 {
						if d := time.Now().UnixNano() - s; d > 0 {
							tlsDurNs.Add(d)
						}
					}
				}
			},
			GotConn: func(info httptrace.GotConnInfo) {
				reused.Store(info.Reused)
			},
			WroteRequest: func(httptrace.WroteRequestInfo) {
				wroteReqNs.Store(time.Now().UnixNano())
			},
			GotFirstResponseByte: func() {
				now := time.Now().UnixNano()
				firstByteNs.Store(now)
				if s := wroteReqNs.Load(); s > 0 && now > s {
					ttfbDurNs.Store(now - s)
				}
			},
		}
		reqCtx = httptrace.WithClientTrace(ctx, trace)
	}

	req, err := http.NewRequestWithContext(reqCtx, method, u, reqBody)
	if err != nil {
		if record {
			c.errCount.Add(1)
			c.netErrCounts[netErrOther].Add(1)
			call.RecordError()
			c.recordErrorSample(netErrOther, err.Error())
		}
		if c.debug {
			log.Printf("build request: %v", err)
		}
		return
	}

	req.Header.Set("User-Agent", "hammer/"+version)
	if method == "PATCH" || method == "PUT" || method == "POST" || body != "" {
		switch ctype {
		case "REST":
			req.Header.Set("Content-Type", "application/json; charset=utf-8")
		case "WWW":
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		case "":
			// no default
		default:
			req.Header.Set("Content-Type", ctype)
		}
	}
	// Apply per-call / CLI headers, preserving repeatable multi-value headers
	// while still overriding default User-Agent and auto-inferred Content-Type.
	cleared := map[string]bool{}
	for _, kv := range hdrList {
		if strings.EqualFold(kv.Key, "Host") {
			req.Host = kv.Value
			continue
		}
		canon := http.CanonicalHeaderKey(kv.Key)
		if !cleared[canon] {
			req.Header.Del(canon)
			cleared[canon] = true
		}
		req.Header.Add(kv.Key, kv.Value)
	}

	if record && len(body) > 0 {
		c.bytesSent.Add(int64(len(body)))
	}

	t0 := time.Now()
	res, err := c.client.Do(req)
	if err != nil {
		elapsed := time.Since(t0)
		if record {
			cat := classifyErr(err)
			c.netErrCounts[cat].Add(1)
			if cat == netErrCanceled {
				c.canceledCount.Add(1)
			} else {
				c.errCount.Add(1)
				call.RecordError()
				c.recordErrorSample(cat, err.Error())
			}
		}
		if c.debug {
			cat := classifyErr(err)
			log.Printf("response time %s %s err on %s %s: %v",
				elapsed, netErrCategoryNames[cat], method, u, err)
		}
		return
	}

	// Drain & close body so keep-alive can reuse the connection.
	var (
		inspectedBody string
		bodyBytes     int64
	)
	if c.debug || call.HasBodyAssertions() {
		data, _ := io.ReadAll(io.LimitReader(res.Body, maxInspectBodyLen))
		rest, _ := io.Copy(io.Discard, res.Body)
		bodyBytes = int64(len(data)) + rest
		inspectedBody = string(data)
		if c.debug {
			log.Printf("Req: %s %s\nReq Body: %s\nRes: %s\nRes Body: %s",
				method, u, body, res.Status, inspectedBody)
		}
	} else {
		bodyBytes, _ = io.Copy(io.Discard, res.Body)
	}
	res.Body.Close()

	doneTime := time.Now()
	elapsed := doneTime.Sub(t0)

	if !record {
		return
	}

	c.bytesRecv.Add(bodyBytes)
	if d := dnsDurNs.Load(); d > 0 {
		c.dnsNs.Add(d)
		c.dnsCount.Add(1)
	}
	if d := connDurNs.Load(); d > 0 {
		c.connNs.Add(d)
		c.connCount.Add(1)
	}
	if d := tlsDurNs.Load(); d > 0 {
		c.tlsNs.Add(d)
		c.tlsCount.Add(1)
	}
	if d := ttfbDurNs.Load(); d > 0 {
		c.ttfbNs.Add(d)
		c.ttfbCount.Add(1)
	}
	if fb := firstByteNs.Load(); fb > 0 {
		transferDur := doneTime.UnixNano() - fb
		if transferDur < 0 {
			transferDur = 0
		}
		c.transferNs.Add(transferDur)
		c.transferCount.Add(1)
	}
	if reused.Load() {
		c.reusedConns.Add(1)
	}

	if sc := res.StatusCode; sc >= 100 && sc < len(c.statusCounts) {
		c.statusCounts[sc].Add(1)
	}

	statusOK := c.isOK(res.StatusCode)
	if handled, ok := call.AcceptsStatus(res.StatusCode); handled {
		statusOK = ok
	}
	if !statusOK {
		if c.debug {
			log.Printf("status %s for %s %s", res.Status, method, u)
		}
		c.errCount.Add(1)
		call.RecordError()
		return
	}

	if call.ExpectContains != "" && !strings.Contains(inspectedBody, call.ExpectContains) {
		msg := fmt.Sprintf("response body missing %q", call.ExpectContains)
		if c.debug {
			log.Printf("assertion failed for %s %s: %s", method, u, msg)
		}
		c.errCount.Add(1)
		c.netErrCounts[netErrAssertion].Add(1)
		call.RecordError()
		c.recordErrorSample(netErrAssertion, msg)
		return
	}
	if call.ExpectNotContains != "" && strings.Contains(inspectedBody, call.ExpectNotContains) {
		msg := fmt.Sprintf("response body contained forbidden %q", call.ExpectNotContains)
		if c.debug {
			log.Printf("assertion failed for %s %s: %s", method, u, msg)
		}
		c.errCount.Add(1)
		c.netErrCounts[netErrAssertion].Add(1)
		call.RecordError()
		c.recordErrorSample(netErrAssertion, msg)
		return
	}
	if len(call.ExpectJSON) > 0 {
		if jerr := checkExpectJSON(inspectedBody, call.ExpectJSON); jerr != nil {
			msg := jerr.Error()
			if c.debug {
				log.Printf("assertion failed for %s %s: %s", method, u, msg)
			}
			c.errCount.Add(1)
			c.netErrCounts[netErrAssertion].Add(1)
			call.RecordError()
			c.recordErrorSample(netErrAssertion, msg)
			return
		}
	}

	c.recvCount.Add(1)
	c.totalTimeNs.Add(elapsed.Nanoseconds())
	if elapsed > c.slowThreshold {
		c.slowCount.Add(1)
		if !c.quiet {
			log.Printf("Slow response %s -> %s %s", elapsed, method, u)
		}
	}

	call.Record(elapsed.Nanoseconds())
	c.latency.Record(float64(elapsed) / float64(time.Millisecond))
}

// checkExpectJSON parses body as JSON (preserving exact numbers) and checks
// every dot-separated field path (e.g. "code", "data.status", "items.0.id")
// against its expected string value.
func checkExpectJSON(body string, expectations map[string]string) error {
	dec := json.NewDecoder(strings.NewReader(body))
	dec.UseNumber()
	var root any
	if err := dec.Decode(&root); err != nil {
		return fmt.Errorf("response body is not valid JSON: %v", err)
	}
	paths := make([]string, 0, len(expectations))
	for p := range expectations {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, path := range paths {
		want := expectations[path]
		val, ok := lookupJSONPath(root, path)
		if !ok {
			return fmt.Errorf("json field %q not found", path)
		}
		got := formatJSONScalar(val)
		if got != want {
			return fmt.Errorf("json field %q: got %q, want %q", path, got, want)
		}
	}
	return nil
}

func lookupJSONPath(root any, path string) (any, bool) {
	cur := root
	for _, seg := range strings.Split(path, ".") {
		switch node := cur.(type) {
		case map[string]any:
			next, ok := node[seg]
			if !ok {
				return nil, false
			}
			cur = next
		case []any:
			idx, err := strconv.Atoi(seg)
			if err != nil || idx < 0 || idx >= len(node) {
				return nil, false
			}
			cur = node[idx]
		default:
			return nil, false
		}
	}
	return cur, true
}

func formatJSONScalar(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		return x
	case json.Number:
		return x.String()
	case bool:
		return strconv.FormatBool(x)
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return fmt.Sprintf("%v", x)
		}
		return string(b)
	}
}

func (c *Counter) tick() {
	sent := c.sentCount.Load()
	recv := c.recvCount.Load()
	errs := c.errCount.Load()
	slow := c.slowCount.Load()
	total := c.totalTimeNs.Load()

	sps := sent - c.lastSent
	pps := recv - c.lastRecv
	backlog := sent - recv - errs - c.canceledCount.Load()
	c.lastSent = sent
	c.lastRecv = recv

	avg := 0.0
	if recv > 0 {
		avg = float64(total) / float64(recv) / 1e9
	}
	denom := errs + recv
	if denom == 0 {
		denom = 1
	}

	errPct := float64(errs) * 100 / float64(denom)
	errStr := fmt.Sprintf("%d|%.2f%%", errs, errPct)
	errCol := cDim
	if errs > 0 {
		errCol = cRed
	}
	slowPct := float64(slow) * 100 / float64(denom)
	slowStr := fmt.Sprintf("%.2f%%", slowPct)
	slowCol := cDim
	if slowPct > 0 {
		slowCol = cYellow
	}

	log.Printf(" %s %s  %s %s  %s %s  %s %s  %s %s  %s %s",
		pe("SendPS:", cDim), pe(fmt.Sprintf("%4d", sps), cFg, cBold),
		pe("ReceivePS:", cDim), pe(fmt.Sprintf("%4d", pps), cFg, cBold),
		pe("AvgRT:", cDim), pe(fmt.Sprintf("%.4fs", avg), cCyan, cBold),
		pe("Pending:", cDim), pe(fmt.Sprintf("%d", backlog), cFg),
		pe("Err:", cDim), pe(errStr, errCol),
		pe("Slow:", cDim), pe(slowStr, slowCol))
}
