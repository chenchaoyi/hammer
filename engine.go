package main

import (
	"bytes"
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
	"unicode/utf8"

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
	maxErrorSamples     = 5
	maxInspectBodyLen   = 1 << 20 // 1 MiB cap when inspecting body for assertions
	maxPooledInspectCap = 64 << 10
)

// inspectBufPool reuses response body inspection buffers for assertions/debug.
var inspectBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 4096))
	},
}

// reqTrace consolidates per-request httptrace state and pre-bound callbacks
// into one poolable struct, eliminating ~15 heap allocations per request on
// steady-state keep-alive connections.
type reqTrace struct {
	trace        httptrace.ClientTrace
	dnsStartNs   atomic.Int64
	dnsDurNs     atomic.Int64
	connStartNs  atomic.Int64
	connDurNs    atomic.Int64
	tlsStartNs   atomic.Int64
	tlsDurNs     atomic.Int64
	wroteReqNs   atomic.Int64
	firstByteNs  atomic.Int64
	ttfbDurNs    atomic.Int64
	gotConnCount atomic.Int32
	reused       atomic.Bool
	wasIdle      atomic.Bool
}

var reqTracePool = sync.Pool{
	New: func() any {
		rt := &reqTrace{}
		rt.trace = httptrace.ClientTrace{
			DNSStart:             rt.onDNSStart,
			DNSDone:              rt.onDNSDone,
			ConnectStart:         rt.onConnectStart,
			ConnectDone:          rt.onConnectDone,
			TLSHandshakeStart:    rt.onTLSStart,
			TLSHandshakeDone:     rt.onTLSDone,
			GotConn:              rt.onGotConn,
			WroteRequest:         rt.onWroteRequest,
			GotFirstResponseByte: rt.onFirstByte,
		}
		return rt
	},
}

func acquireReqTrace() *reqTrace {
	rt := reqTracePool.Get().(*reqTrace)
	rt.dnsStartNs.Store(0)
	rt.dnsDurNs.Store(0)
	rt.connStartNs.Store(0)
	rt.connDurNs.Store(0)
	rt.tlsStartNs.Store(0)
	rt.tlsDurNs.Store(0)
	rt.wroteReqNs.Store(0)
	rt.firstByteNs.Store(0)
	rt.ttfbDurNs.Store(0)
	rt.gotConnCount.Store(0)
	rt.reused.Store(false)
	rt.wasIdle.Store(false)
	return rt
}

func (rt *reqTrace) onDNSStart(httptrace.DNSStartInfo) {
	rt.dnsStartNs.Store(time.Now().UnixNano())
}

func (rt *reqTrace) onDNSDone(httptrace.DNSDoneInfo) {
	if s := rt.dnsStartNs.Load(); s > 0 {
		if d := time.Now().UnixNano() - s; d > 0 {
			rt.dnsDurNs.Add(d)
		}
	}
}

func (rt *reqTrace) onConnectStart(_, _ string) {
	rt.connStartNs.Store(time.Now().UnixNano())
}

func (rt *reqTrace) onConnectDone(_, _ string, err error) {
	if err == nil {
		if s := rt.connStartNs.Load(); s > 0 {
			if d := time.Now().UnixNano() - s; d > 0 {
				rt.connDurNs.Add(d)
			}
		}
	}
}

func (rt *reqTrace) onTLSStart() {
	rt.tlsStartNs.Store(time.Now().UnixNano())
}

func (rt *reqTrace) onTLSDone(_ tls.ConnectionState, err error) {
	if err == nil {
		if s := rt.tlsStartNs.Load(); s > 0 {
			if d := time.Now().UnixNano() - s; d > 0 {
				rt.tlsDurNs.Add(d)
			}
		}
	}
}

func (rt *reqTrace) onGotConn(info httptrace.GotConnInfo) {
	rt.gotConnCount.Add(1)
	rt.reused.Store(info.Reused)
	rt.wasIdle.Store(info.WasIdle)
}

func (rt *reqTrace) onWroteRequest(httptrace.WroteRequestInfo) {
	rt.wroteReqNs.Store(time.Now().UnixNano())
}

func (rt *reqTrace) onFirstByte() {
	now := time.Now().UnixNano()
	rt.firstByteNs.Store(now)
	if s := rt.wroteReqNs.Load(); s > 0 && now > s {
		rt.ttfbDurNs.Store(now - s)
	}
}

// preparedCall caches a pre-parsed static http.Request template (URL, headers,
// Host, Content-Type, User-Agent) so static requests skip url.Parse and
// per-request header map allocations.
type preparedCall struct {
	baseReq         *http.Request
	staticBodyBytes []byte
}

type compiledJSONExpect struct {
	path  string
	parts []string
	want  string
}

// compiledAssertions pre-computes []byte needles and sorted/split JSON paths
// once per Call so hot-path response validation avoids per-request allocations.
type compiledAssertions struct {
	expectContains    []byte
	expectNotContains []byte
	expectJSON        []compiledJSONExpect
}

func buildCompiledAssertions(call *profile.Call) *compiledAssertions {
	if call == nil || !call.HasBodyAssertions() {
		return nil
	}
	ca := &compiledAssertions{}
	if call.ExpectContains != "" {
		ca.expectContains = []byte(call.ExpectContains)
	}
	if call.ExpectNotContains != "" {
		ca.expectNotContains = []byte(call.ExpectNotContains)
	}
	if len(call.ExpectJSON) > 0 {
		paths := make([]string, 0, len(call.ExpectJSON))
		for p := range call.ExpectJSON {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		ca.expectJSON = make([]compiledJSONExpect, len(paths))
		for i, p := range paths {
			ca.expectJSON[i] = compiledJSONExpect{
				path:  p,
				parts: strings.Split(p, "."),
				want:  call.ExpectJSON[p],
			}
		}
	}
	return ca
}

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
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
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
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return netErrConn
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return netErrConn
	}
	return netErrOther
}

// transportOptions configures the HTTP client/transport layer.
type transportOptions struct {
	proxyURL           string
	insecureTLS        bool
	http1Only          bool
	disableKeepAlive   bool
	disableCompression bool
	disableTrace       bool
	maxConcurrency     int
	certFile           string
	keyFile            string
	caCertFile         string
	sharedTransport    *http.Transport // optional pre-built transport (e.g. reused across probe steps)
}

type Counter struct {
	// Hot per-request atomics separated by cache-line padding to reduce false sharing.
	sentCount     atomic.Int64
	_             [56]byte
	recvCount     atomic.Int64 // 2xx/3xx or extra-OK responses (passing assertions)
	_             [56]byte
	errCount      atomic.Int64 // network errors + non-OK status codes + assertion failures
	canceledCount atomic.Int64 // requests canceled (usually shutdown); not in errCount
	slowCount     atomic.Int64
	_             [40]byte
	totalTimeNs   atomic.Int64
	bytesSent     atomic.Int64
	bytesRecv     atomic.Int64
	_             [40]byte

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

	client        *http.Client
	ownsTransport bool
	profile       *profile.Profile
	defaultUA     string
	disableTrace  bool
	singleCall    *profile.Call
	singlePrep    *preparedCall
	singleAssert  *compiledAssertions
	prepared      map[*profile.Call]*preparedCall
	assertions    map[*profile.Call]*compiledAssertions
	debug         bool
	quiet         bool // suppress per-response "Slow response" lines
}

func buildTransport(opts transportOptions) (*http.Transport, error) {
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

	maxIdlePerHost := 1024
	if opts.maxConcurrency > maxIdlePerHost {
		maxIdlePerHost = opts.maxConcurrency
	}
	maxIdle := 4096
	if maxIdlePerHost*2 > maxIdle {
		maxIdle = maxIdlePerHost * 2
	}

	tr := &http.Transport{
		DisableKeepAlives:   opts.disableKeepAlive,
		DisableCompression:  opts.disableCompression,
		ForceAttemptHTTP2:   !opts.http1Only,
		MaxIdleConns:        maxIdle,
		MaxIdleConnsPerHost: maxIdlePerHost,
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
		if u.Scheme == "" || u.Host == "" {
			return nil, fmt.Errorf("parse proxy %q: must include scheme and host (e.g. http://127.0.0.1:8888)", opts.proxyURL)
		}
		tr.Proxy = http.ProxyURL(u)
	}
	return tr, nil
}

func newCounter(p *profile.Profile, timeout, slow time.Duration, proxyURL string, insecureTLS, debug bool, extraOK map[int]bool) (*Counter, error) {
	return newCounterWithOptions(p, timeout, slow, transportOptions{
		proxyURL:    proxyURL,
		insecureTLS: insecureTLS,
	}, debug, extraOK)
}

func newCounterWithOptions(p *profile.Profile, timeout, slow time.Duration, opts transportOptions, debug bool, extraOK map[int]bool) (*Counter, error) {
	tr := opts.sharedTransport
	ownsTransport := false
	if tr == nil {
		var err error
		tr, err = buildTransport(opts)
		if err != nil {
			return nil, err
		}
		ownsTransport = true
	}

	defaultUA := "hammer/" + version
	c := &Counter{
		client:        &http.Client{Transport: tr, Timeout: timeout},
		ownsTransport: ownsTransport,
		profile:       p,
		slowThreshold: slow,
		extraOKCodes:  extraOK,
		latency:       hist.New(),
		defaultUA:     defaultUA,
		disableTrace:  opts.disableTrace,
		debug:         debug,
	}
	if p != nil {
		calls := p.Calls()
		if len(calls) == 1 {
			c.singleCall = calls[0]
			c.singlePrep = buildPreparedCall(calls[0], defaultUA)
			c.singleAssert = buildCompiledAssertions(calls[0])
		} else if len(calls) > 1 {
			c.prepared = make(map[*profile.Call]*preparedCall, len(calls))
			for _, call := range calls {
				if prep := buildPreparedCall(call, defaultUA); prep != nil {
					c.prepared[call] = prep
				}
				if ca := buildCompiledAssertions(call); ca != nil {
					if c.assertions == nil {
						c.assertions = make(map[*profile.Call]*compiledAssertions, len(calls))
					}
					c.assertions[call] = ca
				}
			}
		}
	}
	return c, nil
}

// Close releases idle HTTP connections owned by this Counter's transport.
func (c *Counter) Close() {
	if c != nil && c.ownsTransport && c.client != nil {
		c.client.CloseIdleConnections()
	}
}

func buildPreparedCall(call *profile.Call, defaultUA string) *preparedCall {
	if call == nil || call.HasURLTemplate() || call.HasHeaderTemplates() || call.StaticURL() == nil {
		return nil
	}
	hdrList := call.StaticHeaders()
	hasCustomCT := false
	for _, kv := range hdrList {
		if strings.EqualFold(kv.Key, "Content-Type") {
			hasCustomCT = true
			break
		}
	}
	// If body is templated on a non-write method with a Type hint and no
	// explicit Content-Type header, Content-Type depends on whether the
	// rendered body is non-empty, so defer to the dynamic request builder.
	if call.HasBodyTemplate() && !hasCustomCT && call.Type != "" &&
		call.Method != "PATCH" && call.Method != "PUT" && call.Method != "POST" {
		return nil
	}
	req, err := http.NewRequest(call.Method, call.URL, nil)
	if err != nil {
		return nil
	}
	applyRequestHeaders(req, call.Method, call.Type, call.Body != "", defaultUA, hdrList)
	prep := &preparedCall{baseReq: req}
	if !call.HasBodyTemplate() && call.Body != "" {
		prep.staticBodyBytes = []byte(call.Body)
	}
	return prep
}

func applyRequestHeaders(req *http.Request, method, ctype string, hasBody bool, defaultUA string, hdrList []profile.HeaderKV) {
	req.Header.Set("User-Agent", defaultUA)
	if method == "PATCH" || method == "PUT" || method == "POST" || hasBody {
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
	if len(hdrList) == 0 {
		return
	}
	if len(hdrList) == 1 {
		kv := hdrList[0]
		if strings.EqualFold(kv.Key, "Host") {
			req.Host = kv.Value
			return
		}
		canon := http.CanonicalHeaderKey(kv.Key)
		req.Header.Del(canon)
		req.Header.Add(kv.Key, kv.Value)
		return
	}
	// Apply per-call / CLI headers, preserving repeatable multi-value headers
	// while still overriding default User-Agent and auto-inferred Content-Type.
	if len(hdrList) <= 8 {
		for i, kv := range hdrList {
			if strings.EqualFold(kv.Key, "Host") {
				req.Host = kv.Value
				continue
			}
			seen := false
			for j := 0; j < i; j++ {
				if strings.EqualFold(hdrList[j].Key, kv.Key) {
					seen = true
					break
				}
			}
			if !seen {
				req.Header.Del(http.CanonicalHeaderKey(kv.Key))
			}
			req.Header.Add(kv.Key, kv.Value)
		}
		return
	}
	cleared := make(map[string]bool, len(hdrList))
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

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	// Walk backward from maxBytes to the start of the last complete UTF-8 rune.
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

func (c *Counter) recordErrorSample(cat netErrCategory, msg string) {
	if cat == netErrCanceled || msg == "" {
		return
	}
	msg = truncateUTF8(msg, 200)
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

	reqCtx := ctx
	var rt *reqTrace
	if record && !c.disableTrace {
		rt = acquireReqTrace()
		reqCtx = httptrace.WithClientTrace(ctx, &rt.trace)
	}

	var prep *preparedCall
	if call == c.singleCall {
		prep = c.singlePrep
	} else if c.prepared != nil {
		prep = c.prepared[call]
	}

	var req *http.Request
	if prep != nil {
		req = prep.baseReq.WithContext(reqCtx)
		if body != "" {
			if prep.staticBodyBytes != nil {
				b := prep.staticBodyBytes
				req.Body = io.NopCloser(bytes.NewReader(b))
				req.ContentLength = int64(len(b))
				req.GetBody = func() (io.ReadCloser, error) {
					return io.NopCloser(bytes.NewReader(b)), nil
				}
			} else {
				s := body
				req.Body = io.NopCloser(strings.NewReader(s))
				req.ContentLength = int64(len(s))
				req.GetBody = func() (io.ReadCloser, error) {
					return io.NopCloser(strings.NewReader(s)), nil
				}
			}
		}
	} else {
		var reqBody io.Reader
		if body != "" {
			reqBody = strings.NewReader(body)
		}
		req, err = http.NewRequestWithContext(reqCtx, method, u, reqBody)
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
		applyRequestHeaders(req, method, ctype, body != "", c.defaultUA, hdrList)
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
		inspectBuf *bytes.Buffer
		inspected  []byte
		bodyBytes  int64
		readErr    error
	)
	if c.debug || call.HasBodyAssertions() {
		inspectBuf = inspectBufPool.Get().(*bytes.Buffer)
		inspectBuf.Reset()
		var n, rest int64
		n, readErr = io.Copy(inspectBuf, io.LimitReader(res.Body, maxInspectBodyLen))
		if readErr == nil {
			rest, readErr = io.Copy(io.Discard, res.Body)
		}
		bodyBytes = n + rest
		inspected = inspectBuf.Bytes()
		if c.debug {
			log.Printf("Req: %s %s\nReq Body: %s\nRes: %s\nRes Body: %s",
				method, u, body, res.Status, string(inspected))
		}
		defer func() {
			if inspectBuf.Cap() <= maxPooledInspectCap {
				inspectBuf.Reset()
				inspectBufPool.Put(inspectBuf)
			}
		}()
	} else {
		bodyBytes, readErr = io.Copy(io.Discard, res.Body)
	}
	res.Body.Close()

	doneTime := time.Now()
	elapsed := doneTime.Sub(t0)

	if readErr != nil {
		if record {
			if bodyBytes > 0 {
				c.bytesRecv.Add(bodyBytes)
			}
			cat := classifyErr(readErr)
			c.netErrCounts[cat].Add(1)
			if cat == netErrCanceled {
				c.canceledCount.Add(1)
			} else {
				c.errCount.Add(1)
				call.RecordError()
				c.recordErrorSample(cat, readErr.Error())
			}
		}
		if c.debug {
			cat := classifyErr(readErr)
			log.Printf("response time %s %s body read err on %s %s: %v",
				elapsed, netErrCategoryNames[cat], method, u, readErr)
		}
		return
	}

	if !record {
		return
	}

	c.bytesRecv.Add(bodyBytes)
	if rt != nil {
		if d := rt.dnsDurNs.Load(); d > 0 {
			c.dnsNs.Add(d)
			c.dnsCount.Add(1)
		}
		if d := rt.connDurNs.Load(); d > 0 {
			c.connNs.Add(d)
			c.connCount.Add(1)
		}
		if d := rt.tlsDurNs.Load(); d > 0 {
			c.tlsNs.Add(d)
			c.tlsCount.Add(1)
		}
		if d := rt.ttfbDurNs.Load(); d > 0 {
			c.ttfbNs.Add(d)
			c.ttfbCount.Add(1)
		}
		if fb := rt.firstByteNs.Load(); fb > 0 {
			transferDur := doneTime.UnixNano() - fb
			if transferDur < 0 {
				transferDur = 0
			}
			c.transferNs.Add(transferDur)
			c.transferCount.Add(1)
		}
		reused := rt.reused.Load()
		if reused {
			c.reusedConns.Add(1)
		}
		// Only recycle rt when exactly one idle keep-alive connection was reused
		// synchronously with no dial/DNS/TLS hooks started (and no redirects/retries).
		if rt.gotConnCount.Load() == 1 && reused && rt.wasIdle.Load() &&
			rt.dnsStartNs.Load() == 0 && rt.connStartNs.Load() == 0 && rt.tlsStartNs.Load() == 0 {
			reqTracePool.Put(rt)
		}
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

	var ca *compiledAssertions
	if call == c.singleCall {
		ca = c.singleAssert
	} else if c.assertions != nil {
		ca = c.assertions[call]
	}

	if call.ExpectContains != "" {
		var needle []byte
		if ca != nil && len(ca.expectContains) > 0 {
			needle = ca.expectContains
		} else {
			needle = []byte(call.ExpectContains)
		}
		if !bytes.Contains(inspected, needle) {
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
	}
	if call.ExpectNotContains != "" {
		var needle []byte
		if ca != nil && len(ca.expectNotContains) > 0 {
			needle = ca.expectNotContains
		} else {
			needle = []byte(call.ExpectNotContains)
		}
		if bytes.Contains(inspected, needle) {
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
	}
	if len(call.ExpectJSON) > 0 {
		var jerr error
		if ca != nil && len(ca.expectJSON) > 0 {
			jerr = checkExpectJSONCompiled(inspected, ca.expectJSON)
		} else {
			jerr = checkExpectJSONBytes(inspected, call.ExpectJSON)
		}
		if jerr != nil {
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
	return checkExpectJSONBytes([]byte(body), expectations)
}

func checkExpectJSONBytes(body []byte, expectations map[string]string) error {
	dec := json.NewDecoder(bytes.NewReader(body))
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

func checkExpectJSONCompiled(body []byte, expectations []compiledJSONExpect) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var root any
	if err := dec.Decode(&root); err != nil {
		return fmt.Errorf("response body is not valid JSON: %v", err)
	}
	for _, exp := range expectations {
		val, ok := lookupJSONPathParts(root, exp.parts)
		if !ok {
			return fmt.Errorf("json field %q not found", exp.path)
		}
		got := formatJSONScalar(val)
		if got != exp.want {
			return fmt.Errorf("json field %q: got %q, want %q", exp.path, got, exp.want)
		}
	}
	return nil
}

func lookupJSONPath(root any, path string) (any, bool) {
	return lookupJSONPathParts(root, strings.Split(path, "."))
}

func lookupJSONPathParts(root any, parts []string) (any, bool) {
	cur := root
	for _, seg := range parts {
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
	if backlog < 0 {
		backlog = 0
	}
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
