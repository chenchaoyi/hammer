package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chenchaoyi/hammer/profile"
)

// netErrCategory names every kind of transport-layer failure we recognize.
type netErrCategory int

const (
	netErrNone netErrCategory = iota
	netErrCanceled
	netErrTimeout
	netErrDNS
	netErrConn
	netErrTLS
	netErrOther
)

var netErrCategoryNames = [...]string{
	netErrNone:     "none",
	netErrCanceled: "canceled",
	netErrTimeout:  "timeout",
	netErrDNS:      "dns",
	netErrConn:     "conn",
	netErrTLS:      "tls",
	netErrOther:    "other",
}

const maxErrorSamples = 5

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

type Counter struct {
	sentCount     atomic.Int64
	recvCount     atomic.Int64 // 2xx/3xx or extra-OK responses
	errCount      atomic.Int64 // network errors + non-OK status codes
	canceledCount atomic.Int64 // requests canceled (usually shutdown); not in errCount
	slowCount     atomic.Int64
	totalTimeNs   atomic.Int64

	lastSent int64
	lastRecv int64

	slowThreshold time.Duration
	extraOKCodes  map[int]bool

	// Per–HTTP-status-code histogram (indices 100-599).
	statusCounts [600]atomic.Int64
	// Per-category network-error histogram.
	netErrCounts [len(netErrCategoryNames)]atomic.Int64

	errSampleMu sync.Mutex
	errSamples  map[string]*ErrorSample

	latMu sync.Mutex
	latMs []float64 // milliseconds, successful responses only

	client  *http.Client
	profile *profile.Profile
	debug   bool
	quiet   bool // suppress per-response "Slow response" lines
}

func newCounter(p *profile.Profile, timeout, slow time.Duration, proxyURL string, insecureTLS, debug bool, extraOK map[int]bool) (*Counter, error) {
	tr := &http.Transport{
		DisableKeepAlives:   false,
		ForceAttemptHTTP2:   true,
		MaxIdleConns:        4096,
		MaxIdleConnsPerHost: 1024,
		IdleConnTimeout:     90 * time.Second,
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: insecureTLS},
	}
	if proxyURL != "" {
		u, err := url.Parse(proxyURL)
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
		latMs:         make([]float64, 0, 4096),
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

	u, body, err := call.Render()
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

	hdrs, err := call.RenderHeaders()
	if err != nil {
		if record {
			c.errCount.Add(1)
			c.netErrCounts[netErrOther].Add(1)
			call.RecordError()
			c.recordErrorSample(netErrOther, err.Error())
		}
		if c.debug {
			log.Printf("render header template for %s %s: %v", method, call.URL, err)
		}
		return
	}

	var reqBody io.Reader
	if body != "" {
		reqBody = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, reqBody)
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
	// Per-call headers override the default User-Agent and auto-inferred Content-Type.
	// net/http ignores req.Header.Set("Host", ...); assign req.Host explicitly.
	for k, v := range hdrs {
		if strings.EqualFold(k, "Host") {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}

	t0 := time.Now()
	res, err := c.client.Do(req)
	elapsed := time.Since(t0)

	if err != nil {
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
	if c.debug {
		data, _ := io.ReadAll(res.Body)
		log.Printf("Req: %s %s\nReq Body: %s\nRes: %s\nRes Body: %s",
			method, u, body, res.Status, string(data))
	} else {
		_, _ = io.Copy(io.Discard, res.Body)
	}
	res.Body.Close()

	if !record {
		return
	}

	if sc := res.StatusCode; sc >= 100 && sc < len(c.statusCounts) {
		c.statusCounts[sc].Add(1)
	}

	if !c.isOK(res.StatusCode) {
		if c.debug {
			log.Printf("status %s for %s %s", res.Status, method, u)
		}
		c.errCount.Add(1)
		call.RecordError()
		return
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

	ms := float64(elapsed) / float64(time.Millisecond)
	c.latMu.Lock()
	c.latMs = append(c.latMs, ms)
	c.latMu.Unlock()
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
