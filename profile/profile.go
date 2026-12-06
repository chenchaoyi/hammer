package profile

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"text/template"
	"time"
)

// seqCounter backs the {{ seq }} template helper across requests.
var seqCounter atomic.Int64

// Call describes one weighted HTTP call in a traffic profile.
type Call struct {
	// Name is an optional human/agent-friendly label for this endpoint
	// (e.g. "create-order"), shown in per-call reports when set.
	Name   string  `json:"Name,omitempty"`
	Weight float32 `json:"Weight"`
	Method string  `json:"Method"`
	URL    string  `json:"URL"`
	Body   string  `json:"Body"`
	// Type is an optional Content-Type hint for write methods:
	// "REST" → application/json; charset=utf-8
	// "WWW"  → application/x-www-form-urlencoded
	// any other non-empty value is used as-is.
	Type string `json:"Type,omitempty"`
	// Headers are sent with every request for this call. If a header
	// conflicts with the Content-Type implied by Type, Headers wins.
	Headers map[string]string `json:"Headers,omitempty"`

	randomWeight float32
	urlTmpl      *template.Template // nil when URL has no {{ }} placeholders
	bodyTmpl     *template.Template
	headerTmpls  map[string]*template.Template // nil when no header value has {{ }}

	count       atomic.Int64
	errCount    atomic.Int64
	totalTimeNs atomic.Int64

	latMu sync.Mutex
	latMs []float64
}

func (c *Call) Record(d int64) {
	c.count.Add(1)
	c.totalTimeNs.Add(d)
	ms := float64(d) / float64(time.Millisecond)
	c.latMu.Lock()
	c.latMs = append(c.latMs, ms)
	c.latMu.Unlock()
}

// RecordError records a failed request (network error or non-OK status) for
// this call.
func (c *Call) RecordError() {
	c.errCount.Add(1)
}

// Count returns the number of successful requests recorded for this call.
func (c *Call) Count() int64 { return c.count.Load() }

// Errors returns the number of failed requests recorded for this call.
func (c *Call) Errors() int64 { return c.errCount.Load() }

// TotalTimeNs returns the cumulative response time of successful requests.
func (c *Call) TotalTimeNs() int64 { return c.totalTimeNs.Load() }

// LatenciesMs returns a snapshot copy of successful response latencies (ms).
func (c *Call) LatenciesMs() []float64 {
	c.latMu.Lock()
	out := append([]float64(nil), c.latMs...)
	c.latMu.Unlock()
	return out
}

// Render returns the URL and body to use for one request, expanding any
// {{ }} placeholders. When the call has no templates both fields are
// returned verbatim and no allocations are performed.
func (c *Call) Render() (url, body string, err error) {
	url, body = c.URL, c.Body
	if c.urlTmpl != nil {
		var b bytes.Buffer
		if err := c.urlTmpl.Execute(&b, nil); err != nil {
			return "", "", fmt.Errorf("render URL template: %w", err)
		}
		url = b.String()
	}
	if c.bodyTmpl != nil {
		var b bytes.Buffer
		if err := c.bodyTmpl.Execute(&b, nil); err != nil {
			return "", "", fmt.Errorf("render body template: %w", err)
		}
		body = b.String()
	}
	return url, body, nil
}

// RenderHeaders returns the HTTP headers to send for one request, expanding
// any {{ }} placeholders in header values. When no headers use templates,
// c.Headers is returned directly with zero allocations.
func (c *Call) RenderHeaders() (map[string]string, error) {
	if len(c.headerTmpls) == 0 {
		return c.Headers, nil
	}
	out := make(map[string]string, len(c.Headers))
	for k, v := range c.Headers {
		if tmpl, ok := c.headerTmpls[k]; ok {
			var b bytes.Buffer
			if err := tmpl.Execute(&b, nil); err != nil {
				return nil, fmt.Errorf("render header %q template: %w", k, err)
			}
			out[k] = b.String()
		} else {
			out[k] = v
		}
	}
	return out, nil
}

func (c *Call) String() string {
	n := c.count.Load()
	errs := c.errCount.Load()
	avg := 0.0
	if n > 0 {
		avg = float64(c.totalTimeNs.Load()) / float64(n) / 1e9
	}
	label := fmt.Sprintf("%s %s", c.Method, c.URL)
	if c.Name != "" {
		label = fmt.Sprintf("%s (%s)", c.Name, label)
	}
	if errs > 0 {
		return fmt.Sprintf("API: %s\nTotal Call: %d  Errors: %d\nAvg RT: %.4fs", label, n, errs, avg)
	}
	return fmt.Sprintf("API: %s\nTotal Call: %d\nAvg RT: %.4fs", label, n, avg)
}

// Profile is a weighted set of Calls.
type Profile struct {
	totalWeight float32
	calls       []*Call
}

// Calls returns the profile's calls in their declared order. The returned
// slice and its elements live for the lifetime of the Profile; callers
// must not mutate them.
func (p *Profile) Calls() []*Call { return p.calls }

// TotalWeight returns the sum of all call weights in the profile.
func (p *Profile) TotalWeight() float32 { return p.totalWeight }

// ApplyDefaultHeaders merges default headers (e.g. CLI -header flags) onto
// every call in the profile. Per-call headers take precedence (case-insensitive).
func (p *Profile) ApplyDefaultHeaders(defaults map[string]string) error {
	if len(defaults) == 0 {
		return nil
	}
	for _, c := range p.calls {
		for k, v := range defaults {
			if hasHeaderCaseInsensitive(c.Headers, k) {
				continue
			}
			t, err := compileTemplate("header:"+k, v)
			if err != nil {
				return fmt.Errorf("header %q template for %s %s: %w", k, c.Method, c.URL, err)
			}
			if c.Headers == nil {
				c.Headers = make(map[string]string)
			}
			c.Headers[k] = v
			if t != nil {
				if c.headerTmpls == nil {
					c.headerTmpls = make(map[string]*template.Template)
				}
				c.headerTmpls[k] = t
			}
		}
	}
	return nil
}

func hasHeaderCaseInsensitive(hdrs map[string]string, key string) bool {
	for k := range hdrs {
		if strings.EqualFold(k, key) {
			return true
		}
	}
	return false
}

// LoadFromFile parses a traffic profile from a file containing a stream of
// JSON-encoded Call objects (one after another, optionally separated by
// whitespace).
func LoadFromFile(path string) (*Profile, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	p, err := LoadFromReader(f)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return p, nil
}

// LoadFromReader parses a traffic profile from any reader. It accepts either
// form interchangeably:
//
//   - a JSON array of Call objects:  [ {…}, {…} ]   (the natural shape most
//     callers and agents reach for first), or
//   - a bare stream of Call objects: {…} {…}        (concatenated, whitespace
//     between them optional).
//
// This lets callers feed a profile from stdin or any other source without
// first materializing a file.
func LoadFromReader(r io.Reader) (*Profile, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, fmt.Errorf("no calls found")
	}

	p := &Profile{}
	dec := json.NewDecoder(bytes.NewReader(data))

	// Peek the first JSON token to tell an array apart from an object stream
	// without consuming a whole value.
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if d, ok := tok.(json.Delim); ok && d == '[' {
		// JSON array form: decode each element until the closing ']'.
		for dec.More() {
			c := &Call{}
			if err := dec.Decode(c); err != nil {
				return nil, err
			}
			if err := p.add(c); err != nil {
				return nil, err
			}
		}
		// Consume closing ']' and reject any trailing garbage.
		endTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if ed, ok := endTok.(json.Delim); !ok || ed != ']' {
			return nil, fmt.Errorf("expected closing ']', got %v", endTok)
		}
		if extra, err := dec.Token(); err != io.EOF {
			if err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("unexpected trailing token %v after JSON array", extra)
		}
	} else {
		// Object-stream form. The peeked token was the opening '{' of the
		// first object, so re-decode from the start rather than mid-object.
		dec = json.NewDecoder(bytes.NewReader(data))
		for {
			c := &Call{}
			if err := dec.Decode(c); err == io.EOF {
				break
			} else if err != nil {
				return nil, err
			}
			if err := p.add(c); err != nil {
				return nil, err
			}
		}
	}

	if len(p.calls) == 0 {
		return nil, fmt.Errorf("no calls found")
	}
	return p, nil
}

// SingleCall builds a one-call profile from explicit parameters, compiling
// URL/body templates exactly like a file-loaded profile. It powers hammer's
// zero-config mode, where an agent targets a single URL via flags instead of
// authoring a profile file.
func SingleCall(method, url, body, ctype string, headers map[string]string) (*Profile, error) {
	p := &Profile{}
	c := &Call{
		Weight:  1,
		Method:  method,
		URL:     url,
		Body:    body,
		Type:    ctype,
		Headers: headers,
	}
	if err := p.add(c); err != nil {
		return nil, err
	}
	return p, nil
}

// add normalizes, validates, compiles templates for, and appends a single
// Call, accumulating its weight. It is the shared core of every loader.
func (p *Profile) add(c *Call) error {
	c.Name = strings.TrimSpace(c.Name)
	c.Method = strings.ToUpper(strings.TrimSpace(c.Method))
	c.URL = strings.TrimSpace(c.URL)
	c.Type = normalizeType(c.Type)
	if c.Weight <= 0 {
		return fmt.Errorf("call %s %s has non-positive weight", c.Method, c.URL)
	}
	if c.Method == "" {
		return fmt.Errorf("call %s missing HTTP method", c.URL)
	}
	if c.URL == "" {
		return fmt.Errorf("call %s missing URL", c.Method)
	}
	if t, err := compileTemplate("url", c.URL); err != nil {
		return fmt.Errorf("URL template for %s %s: %w", c.Method, c.URL, err)
	} else {
		c.urlTmpl = t
	}
	if t, err := compileTemplate("body", c.Body); err != nil {
		return fmt.Errorf("body template for %s %s: %w", c.Method, c.URL, err)
	} else {
		c.bodyTmpl = t
	}
	for k, v := range c.Headers {
		t, err := compileTemplate("header:"+k, v)
		if err != nil {
			return fmt.Errorf("header %q template for %s %s: %w", k, c.Method, c.URL, err)
		}
		if t != nil {
			if c.headerTmpls == nil {
				c.headerTmpls = make(map[string]*template.Template)
			}
			c.headerTmpls[k] = t
		}
	}
	p.totalWeight += c.Weight
	c.randomWeight = p.totalWeight
	p.calls = append(p.calls, c)
	return nil
}

// normalizeType uppercases the built-in shorthand hints ("REST", "WWW") while
// preserving the original casing of raw Content-Type values (e.g.
// "application/xml" or "multipart/form-data; boundary=AbC").
func normalizeType(s string) string {
	s = strings.TrimSpace(s)
	switch {
	case strings.EqualFold(s, "REST"):
		return "REST"
	case strings.EqualFold(s, "WWW"):
		return "WWW"
	default:
		return s
	}
}

// NextCall picks a call according to its weight.
func (p *Profile) NextCall() *Call {
	r := rand.Float32() * p.totalWeight
	for _, c := range p.calls {
		if r <= c.randomWeight {
			return c
		}
	}
	return p.calls[len(p.calls)-1]
}

func (p *Profile) Print() string {
	var b strings.Builder
	for _, c := range p.calls {
		b.WriteString(c.String())
		b.WriteString("\n+++++++\n")
	}
	return b.String()
}

// --- Templating ---------------------------------------------------------

// tmplFuncs are the helpers available inside URL / Body templates.
// math/rand/v2 is used throughout: its top-level functions are
// lock-free, so heavy templates do not serialize the load loop.
var tmplFuncs = template.FuncMap{
	"randInt": func(n int) (int, error) {
		if n <= 0 {
			return 0, fmt.Errorf("randInt requires n > 0, got %d", n)
		}
		return rand.IntN(n), nil
	},
	"randIntRange": func(lo, hi int) (int, error) {
		if hi <= lo {
			return 0, fmt.Errorf("randIntRange requires hi > lo, got [%d, %d)", lo, hi)
		}
		return lo + rand.IntN(hi-lo), nil
	},
	"randString": randString,
	"uuid":       newUUIDv4,
	"now":        func() int64 { return time.Now().Unix() },
	"nowNano":    func() int64 { return time.Now().UnixNano() },
	"pickOne":    pickOne,
	"env":        os.Getenv,
	"seq":        func() int64 { return seqCounter.Add(1) },
}

func pickOne(args ...string) string {
	if len(args) == 0 {
		return ""
	}
	return args[rand.IntN(len(args))]
}

const alnum = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

func randString(n int) string {
	if n <= 0 {
		return ""
	}
	b := make([]byte, n)
	for i := range b {
		b[i] = alnum[rand.IntN(len(alnum))]
	}
	return string(b)
}

func newUUIDv4() string {
	var b [16]byte
	binary.LittleEndian.PutUint64(b[0:8], rand.Uint64())
	binary.LittleEndian.PutUint64(b[8:16], rand.Uint64())
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant 10xx
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// compileTemplate returns nil (no error) when text contains no template
// markers, so callers can skip Execute() and avoid allocations.
func compileTemplate(name, text string) (*template.Template, error) {
	if !strings.Contains(text, "{{") {
		return nil, nil
	}
	return template.New(name).Funcs(tmplFuncs).Parse(text)
}
