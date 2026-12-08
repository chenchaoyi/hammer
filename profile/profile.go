package profile

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"text/template"
	"time"

	"github.com/chenchaoyi/hammer/internal/hist"
)

// seqCounter backs the {{ seq }} template helper across requests.
var seqCounter atomic.Int64

// tmplBufPool reuses scratch buffers during text/template rendering to avoid
// per-request heap allocations.
var tmplBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 256))
	},
}

const maxPooledTmplBufCap = 64 << 10 // 64 KiB cap so giant bodies aren't pinned in pool

// HeaderKV is a single HTTP header name/value pair, allowing repeated header
// names (e.g. multiple Cookie or X-Tag headers).
type HeaderKV struct {
	Key   string
	Value string
}

// DataPool holds rows loaded from a CSV file (with a header row) so requests
// can inject correlated real-world test data via {{ data "column" }}.
type DataPool struct {
	rows []map[string]string
	next atomic.Uint64
}

// LoadDataCSV loads a CSV file whose first row names the columns.
func LoadDataCSV(path string) (*DataPool, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return LoadDataCSVFromReader(f)
}

// LoadDataCSVFromReader parses CSV data with a header row into a DataPool.
func LoadDataCSVFromReader(r io.Reader) (*DataPool, error) {
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = -1
	headers, err := cr.Read()
	if err != nil {
		return nil, fmt.Errorf("read CSV header: %w", err)
	}
	for i := range headers {
		headers[i] = strings.TrimSpace(headers[i])
	}
	var rows []map[string]string
	for {
		rec, err := cr.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read CSV row: %w", err)
		}
		if len(rec) == 0 {
			continue
		}
		row := make(map[string]string, len(headers))
		for i, col := range headers {
			if col == "" {
				continue
			}
			if i < len(rec) {
				row[col] = rec[i]
			} else {
				row[col] = ""
			}
		}
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("CSV data file has no data rows")
	}
	return &DataPool{rows: rows}, nil
}

// Len returns the number of rows in the pool.
func (d *DataPool) Len() int {
	if d == nil {
		return 0
	}
	return len(d.rows)
}

// NextRow returns the next row in round-robin order (lock-free).
func (d *DataPool) NextRow() map[string]string {
	if d == nil || len(d.rows) == 0 {
		return nil
	}
	idx := (d.next.Add(1) - 1) % uint64(len(d.rows))
	return d.rows[idx]
}

// --- Cached line files for pickFile / nextFile ---------------------------

type linePool struct {
	lines []string
	next  atomic.Uint64
}

var (
	filePoolMu sync.RWMutex
	filePools  = map[string]*linePool{}
)

func loadLinePool(path string) (*linePool, error) {
	filePoolMu.RLock()
	if lp, ok := filePools[path]; ok {
		filePoolMu.RUnlock()
		return lp, nil
	}
	filePoolMu.RUnlock()

	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var lines []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line != "" {
			lines = append(lines, line)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(lines) == 0 {
		return nil, fmt.Errorf("file %q contains no non-empty lines", path)
	}
	lp := &linePool{lines: lines}

	filePoolMu.Lock()
	filePools[path] = lp
	filePoolMu.Unlock()
	return lp, nil
}

// ClearFilePoolCache clears cached line pools (useful in tests).
func ClearFilePoolCache() {
	filePoolMu.Lock()
	filePools = map[string]*linePool{}
	filePoolMu.Unlock()
}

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
	// Optional business-level response assertions.
	ExpectStatus      []int             `json:"ExpectStatus,omitempty"`
	ExpectContains    string            `json:"ExpectContains,omitempty"`
	ExpectNotContains string            `json:"ExpectNotContains,omitempty"`
	ExpectJSON        map[string]string `json:"ExpectJSON,omitempty"`

	// headerList preserves multi-value headers (e.g. repeated CLI -header flags).
	headerList      []HeaderKV
	headerListTmpls map[int]*template.Template
	expectStatusSet map[int]bool
	randomWeight    float32
	urlTmpl         *template.Template // nil when URL has no {{ }} placeholders
	bodyTmpl        *template.Template
	headerTmpls     map[string]*template.Template // nil when no header value has {{ }}
	staticURL       *url.URL                      // pre-parsed URL when urlTmpl == nil
	usesDataPool    bool
	count           atomic.Int64
	errCount        atomic.Int64
	totalTimeNs     atomic.Int64
	latency         *hist.Tracker
}

// StaticURL returns the pre-parsed *url.URL when the call URL has no template
// placeholders and parsed cleanly at load time, or nil otherwise.
func (c *Call) StaticURL() *url.URL { return c.staticURL }

// HasURLTemplate reports whether URL contains {{ }} template expressions.
func (c *Call) HasURLTemplate() bool { return c.urlTmpl != nil }

// HasBodyTemplate reports whether Body contains {{ }} template expressions.
func (c *Call) HasBodyTemplate() bool { return c.bodyTmpl != nil }

// HasHeaderTemplates reports whether any header value contains {{ }} template expressions.
func (c *Call) HasHeaderTemplates() bool {
	return len(c.headerListTmpls) > 0 || len(c.headerTmpls) > 0
}

// StaticHeaders returns the pre-sorted, immutable header list for calls without
// header templates (or nil if header templates are present).
func (c *Call) StaticHeaders() []HeaderKV {
	if c.HasHeaderTemplates() {
		return nil
	}
	return c.headerList
}

func (c *Call) initTracker() {
	if c.latency == nil {
		c.latency = hist.New()
	}
}

func (c *Call) Record(d int64) {
	c.initTracker()
	c.count.Add(1)
	c.totalTimeNs.Add(d)
	c.latency.Record(float64(d) / float64(time.Millisecond))
}

// RecordError records a failed request (network error, non-OK status, or body
// assertion failure) for this call.
func (c *Call) RecordError() {
	c.errCount.Add(1)
}

// Count returns the number of successful requests recorded for this call.
func (c *Call) Count() int64 { return c.count.Load() }

// Errors returns the number of failed requests recorded for this call.
func (c *Call) Errors() int64 { return c.errCount.Load() }

// TotalTimeNs returns the cumulative response time of successful requests.
func (c *Call) TotalTimeNs() int64 { return c.totalTimeNs.Load() }

// LatencySnapshot returns bounded-memory percentile stats for this call.
func (c *Call) LatencySnapshot() hist.Snapshot {
	if c.latency == nil {
		return hist.Snapshot{}
	}
	return c.latency.Snapshot()
}

// HasBodyAssertions reports whether the response body must be inspected for
// substring or JSON field assertions.
func (c *Call) HasBodyAssertions() bool {
	return c.ExpectContains != "" || c.ExpectNotContains != "" || len(c.ExpectJSON) > 0
}

// AcceptsStatus checks per-call ExpectStatus when configured. If ExpectStatus
// is empty, handled is false and the caller should apply global status rules.
func (c *Call) AcceptsStatus(code int) (handled, ok bool) {
	if len(c.expectStatusSet) == 0 {
		return false, false
	}
	return true, c.expectStatusSet[code]
}

// renderData carries the per-request CSV row into text/template execution.
type renderData struct {
	Row map[string]string
}

func execTemplate(t *template.Template, row map[string]string) (string, error) {
	b := tmplBufPool.Get().(*bytes.Buffer)
	b.Reset()
	var data any
	if row != nil {
		data = renderData{Row: row}
	}
	err := t.Execute(b, data)
	var out string
	if err == nil {
		out = b.String()
	}
	if b.Cap() <= maxPooledTmplBufCap {
		b.Reset()
		tmplBufPool.Put(b)
	}
	if err != nil {
		return "", err
	}
	return out, nil
}

// Render returns the URL and body to use for one request, expanding any
// {{ }} placeholders. When the call has no templates both fields are
// returned verbatim and no allocations are performed.
func (c *Call) Render() (url, body string, err error) {
	return c.renderWithRow(nil)
}

func (c *Call) renderWithRow(row map[string]string) (url, body string, err error) {
	url, body = c.URL, c.Body
	if c.urlTmpl != nil {
		u, err := execTemplate(c.urlTmpl, row)
		if err != nil {
			return "", "", fmt.Errorf("render URL template: %w", err)
		}
		url = u
	}
	if c.bodyTmpl != nil {
		b, err := execTemplate(c.bodyTmpl, row)
		if err != nil {
			return "", "", fmt.Errorf("render body template: %w", err)
		}
		body = b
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
			val, err := execTemplate(tmpl, nil)
			if err != nil {
				return nil, fmt.Errorf("render header %q template: %w", k, err)
			}
			out[k] = val
		} else {
			out[k] = v
		}
	}
	return out, nil
}

// RenderRequest expands URL, Body, and all headers (preserving multi-value
// headers) using one consistent CSV row from row (may be nil).
func (c *Call) RenderRequest(row map[string]string) (url, body string, headers []HeaderKV, err error) {
	url, body, err = c.renderWithRow(row)
	if err != nil {
		return "", "", nil, err
	}
	if len(c.headerList) > 0 {
		if len(c.headerListTmpls) == 0 {
			return url, body, c.headerList, nil
		}
		out := make([]HeaderKV, len(c.headerList))
		for i, kv := range c.headerList {
			if tmpl, ok := c.headerListTmpls[i]; ok {
				val, err := execTemplate(tmpl, row)
				if err != nil {
					return "", "", nil, fmt.Errorf("render header %q template: %w", kv.Key, err)
				}
				out[i] = HeaderKV{Key: kv.Key, Value: val}
			} else {
				out[i] = kv
			}
		}
		return url, body, out, nil
	}
	if len(c.Headers) == 0 {
		return url, body, nil, nil
	}
	out := make([]HeaderKV, 0, len(c.Headers))
	for k, v := range c.Headers {
		val := v
		if tmpl, ok := c.headerTmpls[k]; ok {
			rendered, err := execTemplate(tmpl, row)
			if err != nil {
				return "", "", nil, fmt.Errorf("render header %q template: %w", k, err)
			}
			val = rendered
		}
		out = append(out, HeaderKV{Key: k, Value: val})
	}
	return url, body, out, nil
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
	dataPool    *DataPool
}

// Calls returns the profile's calls in their declared order. The returned
// slice and its elements live for the lifetime of the Profile; callers
// must not mutate them.
func (p *Profile) Calls() []*Call { return p.calls }

// TotalWeight returns the sum of all call weights in the profile.
func (p *Profile) TotalWeight() float32 { return p.totalWeight }

// SetDataPool attaches an optional CSV DataPool for {{ data "col" }} expansion.
func (p *Profile) SetDataPool(dp *DataPool) { p.dataPool = dp }

// NextDataRow returns the next row from the profile's DataPool (or nil).
func (p *Profile) NextDataRow() map[string]string {
	if p.dataPool == nil {
		return nil
	}
	return p.dataPool.NextRow()
}

// ApplyDefaultHeaders merges default headers (e.g. CLI -header flags) onto
// every call in the profile. Per-call headers take precedence (case-insensitive).
func (p *Profile) ApplyDefaultHeaders(defaults map[string]string) error {
	if len(defaults) == 0 {
		return nil
	}
	keys := make([]string, 0, len(defaults))
	for k := range defaults {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	list := make([]HeaderKV, 0, len(keys))
	for _, k := range keys {
		list = append(list, HeaderKV{Key: k, Value: defaults[k]})
	}
	return p.ApplyDefaultHeaderList(list)
}

// ApplyDefaultHeaderList merges repeatable CLI headers onto every call in the
// profile, preserving multi-value headers while giving per-call headers priority.
func (p *Profile) ApplyDefaultHeaderList(defaults []HeaderKV) error {
	if len(defaults) == 0 {
		return nil
	}
	for _, c := range p.calls {
		// Snapshot keys already set on the call itself.
		existingKeys := map[string]bool{}
		for k := range c.Headers {
			existingKeys[strings.ToLower(k)] = true
		}
		for _, kv := range c.headerList {
			existingKeys[strings.ToLower(kv.Key)] = true
		}
		if len(c.headerList) == 0 && len(c.Headers) > 0 {
			c.initHeaderListFromMap()
		}
		for _, kv := range defaults {
			if existingKeys[strings.ToLower(kv.Key)] {
				continue
			}
			t, err := compileTemplate("header:"+kv.Key, kv.Value)
			if err != nil {
				return fmt.Errorf("header %q template for %s %s: %w", kv.Key, c.Method, c.URL, err)
			}
			idx := len(c.headerList)
			c.headerList = append(c.headerList, kv)
			if c.Headers == nil {
				c.Headers = make(map[string]string)
			}
			c.Headers[kv.Key] = kv.Value
			if t != nil {
				if c.headerTmpls == nil {
					c.headerTmpls = make(map[string]*template.Template)
				}
				c.headerTmpls[kv.Key] = t
				if c.headerListTmpls == nil {
					c.headerListTmpls = make(map[int]*template.Template)
				}
				c.headerListTmpls[idx] = t
			}
		}
	}
	return nil
}

// ApplyDefaultAssertions fills in ExpectContains / ExpectNotContains on any
// call that doesn't already define its own.
func (p *Profile) ApplyDefaultAssertions(contains, notContains string) {
	for _, c := range p.calls {
		if contains != "" && c.ExpectContains == "" {
			c.ExpectContains = contains
		}
		if notContains != "" && c.ExpectNotContains == "" {
			c.ExpectNotContains = notContains
		}
	}
}

// ApplyDefaultJSONAssertions merges CLI -expect-json path=value assertions onto
// every call without overwriting per-call expectations for the same path.
func (p *Profile) ApplyDefaultJSONAssertions(assertions map[string]string) {
	if len(assertions) == 0 {
		return
	}
	for _, c := range p.calls {
		if c.ExpectJSON == nil {
			c.ExpectJSON = make(map[string]string, len(assertions))
		}
		for k, v := range assertions {
			if _, exists := c.ExpectJSON[k]; !exists {
				c.ExpectJSON[k] = v
			}
		}
	}
}

func (c *Call) initHeaderListFromMap() {
	keys := make([]string, 0, len(c.Headers))
	for k := range c.Headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	c.headerList = make([]HeaderKV, 0, len(keys))
	for i, k := range keys {
		c.headerList = append(c.headerList, HeaderKV{Key: k, Value: c.Headers[k]})
		if t, ok := c.headerTmpls[k]; ok {
			if c.headerListTmpls == nil {
				c.headerListTmpls = make(map[int]*template.Template)
			}
			c.headerListTmpls[i] = t
		}
	}
}

// LoadFromFile parses a traffic profile from a file containing a JSON array or
// stream of Call objects.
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
// a JSON array of Call objects or a bare stream of Call objects.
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

	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if d, ok := tok.(json.Delim); ok && d == '[' {
		for dec.More() {
			c := &Call{}
			if err := dec.Decode(c); err != nil {
				return nil, err
			}
			if err := p.add(c); err != nil {
				return nil, err
			}
		}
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
// URL/body/header templates exactly like a file-loaded profile.
func SingleCall(method, url, body, ctype string, headers map[string]string) (*Profile, error) {
	p := &Profile{}
	var hdrCopy map[string]string
	if len(headers) > 0 {
		hdrCopy = make(map[string]string, len(headers))
		for k, v := range headers {
			hdrCopy[k] = v
		}
	}
	c := &Call{
		Weight:  1,
		Method:  method,
		URL:     url,
		Body:    body,
		Type:    ctype,
		Headers: hdrCopy,
	}
	if err := p.add(c); err != nil {
		return nil, err
	}
	return p, nil
}

// SingleCallWithHeaderList builds a one-call profile preserving repeatable
// multi-value headers.
func SingleCallWithHeaderList(method, url, body, ctype string, headers []HeaderKV) (*Profile, error) {
	p := &Profile{}
	c := &Call{
		Weight:     1,
		Method:     method,
		URL:        url,
		Body:       body,
		Type:       ctype,
		headerList: append([]HeaderKV(nil), headers...),
	}
	if len(headers) > 0 {
		c.Headers = make(map[string]string, len(headers))
		for _, kv := range headers {
			c.Headers[kv.Key] = kv.Value
		}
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
	c.latency = hist.New()
	w64 := float64(c.Weight)
	if math.IsNaN(w64) || math.IsInf(w64, 0) || c.Weight <= 0 {
		return fmt.Errorf("call %s %s has invalid weight %v (must be finite and > 0)", c.Method, c.URL, c.Weight)
	}
	if math.IsInf(float64(p.totalWeight+c.Weight), 0) {
		return fmt.Errorf("call %s %s overflows total profile weight", c.Method, c.URL)
	}
	if c.Method == "" {
		return fmt.Errorf("call %s missing HTTP method", c.URL)
	}
	if c.URL == "" {
		return fmt.Errorf("call %s missing URL", c.Method)
	}
	if len(c.ExpectStatus) > 0 {
		c.expectStatusSet = make(map[int]bool, len(c.ExpectStatus))
		for _, code := range c.ExpectStatus {
			if code < 100 || code >= 600 {
				return fmt.Errorf("call %s %s has invalid ExpectStatus %d", c.Method, c.URL, code)
			}
			c.expectStatusSet[code] = true
		}
	}
	if t, err := compileTemplate("url", c.URL); err != nil {
		return fmt.Errorf("URL template for %s %s: %w", c.Method, c.URL, err)
	} else {
		c.urlTmpl = t
		if t == nil {
			if parsed, perr := url.Parse(c.URL); perr == nil {
				c.staticURL = parsed
			}
		}
	}
	if t, err := compileTemplate("body", c.Body); err != nil {
		return fmt.Errorf("body template for %s %s: %w", c.Method, c.URL, err)
	} else {
		c.bodyTmpl = t
	}
	if len(c.headerList) > 0 {
		for i, kv := range c.headerList {
			t, err := compileTemplate("header:"+kv.Key, kv.Value)
			if err != nil {
				return fmt.Errorf("header %q template for %s %s: %w", kv.Key, c.Method, c.URL, err)
			}
			if t != nil {
				if c.headerListTmpls == nil {
					c.headerListTmpls = make(map[int]*template.Template)
				}
				c.headerListTmpls[i] = t
				if c.headerTmpls == nil {
					c.headerTmpls = make(map[string]*template.Template)
				}
				c.headerTmpls[kv.Key] = t
			}
		}
	} else if len(c.Headers) > 0 {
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
		// Pre-populate headerList once so RenderRequest avoids per-request slice
		// allocation on static JSON profiles.
		c.initHeaderListFromMap()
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
	if len(p.calls) == 1 {
		return p.calls[0]
	}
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

// tmplFuncs are the helpers available inside URL / Body / Header templates.
// math/rand/v2 and atomic counters are lock-free so heavy templates do not
// serialize the load loop.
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
		// Use unsigned subtraction so wide signed ranges (e.g. negative lo to
		// positive hi) never overflow int and panic inside rand.IntN.
		span := uint64(hi) - uint64(lo)
		return int(uint64(lo) + rand.Uint64N(span)), nil
	},
	"randString": randString,
	"uuid":       newUUIDv4,
	"now":        func() int64 { return time.Now().Unix() },
	"nowNano":    func() int64 { return time.Now().UnixNano() },
	"pickOne":    pickOne,
	"env":        os.Getenv,
	"seq":        func() int64 { return seqCounter.Add(1) },
	"pickFile": func(path string) (string, error) {
		lp, err := loadLinePool(path)
		if err != nil {
			return "", err
		}
		return lp.lines[rand.IntN(len(lp.lines))], nil
	},
	"nextFile": func(path string) (string, error) {
		lp, err := loadLinePool(path)
		if err != nil {
			return "", err
		}
		idx := (lp.next.Add(1) - 1) % uint64(len(lp.lines))
		return lp.lines[idx], nil
	},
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
	if n <= 64 {
		var buf [64]byte
		for i := 0; i < n; i++ {
			buf[i] = alnum[rand.IntN(len(alnum))]
		}
		return string(buf[:n])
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
	var out [36]byte
	hex.Encode(out[0:8], b[0:4])
	out[8] = '-'
	hex.Encode(out[9:13], b[4:6])
	out[13] = '-'
	hex.Encode(out[14:18], b[6:8])
	out[18] = '-'
	hex.Encode(out[19:23], b[8:10])
	out[23] = '-'
	hex.Encode(out[24:36], b[10:16])
	return string(out[:])
}

// compileTemplate returns nil (no error) when text contains no template
// markers, so callers can skip Execute() and avoid allocations.
// Supports {{ data "col" }} by rewriting it to {{ index .Row "col" }}? Even
// cleaner: register a "data" method on renderData or provide a helper that
// accesses .Row cleanly via a custom FuncMap wrapper?
// Wait: text/template functions don't automatically receive dot (`.`), UNLESS
// passed explicitly or exposed via method `{{ .Data "col" }}` OR we support
// BOTH `{{ data . "col" }}` and `{{ .Data "col" }}` — OR even better: rewrite
// `{{ data "col" }}` cleanly at compile time, OR pass dot automatically!
// Let's provide a tiny compile-time helper so `{{ data "user_id" }}` just works!
func compileTemplate(name, text string) (*template.Template, error) {
	if !strings.Contains(text, "{{") {
		return nil, nil
	}
	// Allow ergonomic {{ data "col" }} syntax (without requiring the user to
	// write `{{ .Data "col" }}`) by binding it to renderData.Data.
	processed := rewriteDataCalls(text)
	return template.New(name).Funcs(tmplFuncs).Parse(processed)
}

// Data returns the value of column col from the current request's CSV row.
func (rd renderData) Data(col string) (string, error) {
	if rd.Row == nil {
		return "", fmt.Errorf("template uses data %q but no -data CSV file was provided", col)
	}
	v, ok := rd.Row[col]
	if !ok {
		return "", fmt.Errorf("CSV column %q not found", col)
	}
	return v, nil
}

// rewriteDataCalls rewrites `{{ data "col" }}` (and variants with whitespace or
// trim markers like `{{- data "col" -}}`) into `{{ .Data "col" }}` so users
// can write clean function-call syntax while staying bound to the per-request row.
func rewriteDataCalls(text string) string {
	if !strings.Contains(text, "data") {
		return text
	}
	var out strings.Builder
	out.Grow(len(text))
	i := 0
	for i < len(text) {
		open := strings.Index(text[i:], "{{")
		if open < 0 {
			out.WriteString(text[i:])
			break
		}
		out.WriteString(text[i : i+open])
		i += open
		closeIdx := strings.Index(text[i:], "}}")
		if closeIdx < 0 {
			out.WriteString(text[i:])
			break
		}
		action := text[i : i+closeIdx+2]
		out.WriteString(rewriteDataAction(action))
		i += closeIdx + 2
	}
	return out.String()
}

func rewriteDataAction(action string) string {
	inner := action[2 : len(action)-2]
	prefix := "{{"
	suffix := "}}"
	if strings.HasPrefix(inner, "-") {
		prefix = "{{-"
		inner = inner[1:]
	}
	if strings.HasSuffix(inner, "-") {
		suffix = "-}}"
		inner = inner[:len(inner)-1]
	}
	trimmed := strings.TrimSpace(inner)
	if strings.HasPrefix(trimmed, "data ") || strings.HasPrefix(trimmed, "data\t") {
		return prefix + " .Data" + trimmed[len("data"):] + " " + suffix
	}
	return action
}
