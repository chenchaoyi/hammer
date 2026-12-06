package profile

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTempProfile(t *testing.T, contents string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "profile.json")
	if err := os.WriteFile(p, []byte(contents), 0o600); err != nil {
		t.Fatalf("write temp profile: %v", err)
	}
	return p
}

func TestLoadFromFile_normalizesAndAccumulatesWeights(t *testing.T) {
	p := writeTempProfile(t, `
		{"Weight": 1, "Method": "get",  "URL": "http://example.com/a", "Body": ""}
		{"Weight": 3, "Method": "post", "URL": "http://example.com/b", "Body": "x", "Type": "rest"}
	`)

	prof, err := LoadFromFile(p)
	if err != nil {
		t.Fatalf("LoadFromFile: %v", err)
	}
	if got, want := len(prof.calls), 2; got != want {
		t.Fatalf("calls=%d, want %d", got, want)
	}
	if prof.calls[0].Method != "GET" {
		t.Errorf("Method not upper-cased: %q", prof.calls[0].Method)
	}
	if prof.calls[1].Type != "REST" {
		t.Errorf("Type not upper-cased: %q", prof.calls[1].Type)
	}
	if prof.totalWeight != 4 {
		t.Errorf("totalWeight=%v, want 4", prof.totalWeight)
	}
	if prof.calls[0].randomWeight != 1 || prof.calls[1].randomWeight != 4 {
		t.Errorf("cumulative weights = %v, %v; want 1, 4",
			prof.calls[0].randomWeight, prof.calls[1].randomWeight)
	}
}

func TestLoadFromFile_missingFile(t *testing.T) {
	if _, err := LoadFromFile("/does/not/exist/profile.json"); err == nil {
		t.Fatal("expected error for missing file")
	}
}

func TestLoadFromFile_emptyFile(t *testing.T) {
	p := writeTempProfile(t, "")
	_, err := LoadFromFile(p)
	if err == nil || !strings.Contains(err.Error(), "no calls") {
		t.Fatalf("expected 'no calls' error, got %v", err)
	}
}

func TestLoadFromFile_invalidJSON(t *testing.T) {
	p := writeTempProfile(t, "{not json}")
	if _, err := LoadFromFile(p); err == nil {
		t.Fatal("expected error on invalid JSON")
	}
}

func TestLoadFromFile_nonPositiveWeight(t *testing.T) {
	p := writeTempProfile(t, `{"Weight": 0, "Method": "GET", "URL": "http://x/"}`)
	_, err := LoadFromFile(p)
	if err == nil || !strings.Contains(err.Error(), "weight") {
		t.Fatalf("expected weight error, got %v", err)
	}
}

// Guards against the historical 2KB read truncation bug.
func TestLoadFromFile_largeStreamNotTruncated(t *testing.T) {
	var b strings.Builder
	const n = 200
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, `{"Weight":1,"Method":"GET","URL":"http://example.com/path-%d","Body":""}`+"\n", i)
	}
	p := writeTempProfile(t, b.String())

	prof, err := LoadFromFile(p)
	if err != nil {
		t.Fatalf("LoadFromFile: %v", err)
	}
	if len(prof.calls) != n {
		t.Errorf("calls=%d, want %d (file likely truncated)", len(prof.calls), n)
	}
}

func TestNextCall_weightedDistribution(t *testing.T) {
	p := writeTempProfile(t, `
		{"Weight": 70, "Method": "GET", "URL": "http://a/", "Body": ""}
		{"Weight": 30, "Method": "GET", "URL": "http://b/", "Body": ""}
	`)
	prof, err := LoadFromFile(p)
	if err != nil {
		t.Fatal(err)
	}

	const total = 100_000
	counts := map[string]int{}
	for i := 0; i < total; i++ {
		counts[prof.NextCall().URL]++
	}
	ratio := float64(counts["http://a/"]) / float64(total)
	// Allow ±2pp drift on a 100k-sample run.
	if ratio < 0.68 || ratio > 0.72 {
		t.Errorf("a-url ratio=%.4f, want 0.70±0.02", ratio)
	}
}

func TestLoadFromFile_parsesHeaders(t *testing.T) {
	p := writeTempProfile(t, `{
		"Weight": 1,
		"Method": "GET",
		"URL": "http://example.com/",
		"Body": "",
		"Headers": {
			"Authorization": "Bearer abc123",
			"X-Trace-Id": "load-test"
		}
	}`)
	prof, err := LoadFromFile(p)
	if err != nil {
		t.Fatalf("LoadFromFile: %v", err)
	}
	got := prof.NextCall().Headers
	if got["Authorization"] != "Bearer abc123" {
		t.Errorf("Authorization=%q, want %q", got["Authorization"], "Bearer abc123")
	}
	if got["X-Trace-Id"] != "load-test" {
		t.Errorf("X-Trace-Id=%q, want %q", got["X-Trace-Id"], "load-test")
	}
}

func TestCall_RenderNoTemplate(t *testing.T) {
	p := writeTempProfile(t, `{"Weight":1,"Method":"GET","URL":"http://x/static","Body":"plain"}`)
	prof, err := LoadFromFile(p)
	if err != nil {
		t.Fatal(err)
	}
	c := prof.NextCall()
	if c.urlTmpl != nil || c.bodyTmpl != nil {
		t.Fatal("templates should not be compiled when no {{ }} present")
	}
	u, b, err := c.Render()
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if u != "http://x/static" || b != "plain" {
		t.Errorf("Render returned %q, %q", u, b)
	}
}

func TestCall_RenderExpandsTemplates(t *testing.T) {
	p := writeTempProfile(t, `{
		"Weight": 1,
		"Method": "GET",
		"URL": "http://x/users/{{ randInt 1000 }}?trace={{ uuid }}",
		"Body": "{\"name\":\"{{ randString 8 }}\",\"region\":\"{{ pickOne \"us\" \"eu\" \"ap\" }}\"}"
	}`)
	prof, err := LoadFromFile(p)
	if err != nil {
		t.Fatal(err)
	}
	c := prof.NextCall()
	if c.urlTmpl == nil || c.bodyTmpl == nil {
		t.Fatal("templates should be compiled")
	}
	u, b, err := c.Render()
	if err != nil {
		t.Fatalf("Render: %v", err)
	}

	// URL: numeric id + uuid; "{{" must be gone.
	if strings.Contains(u, "{{") {
		t.Errorf("URL still has template markers: %q", u)
	}
	if !strings.HasPrefix(u, "http://x/users/") || !strings.Contains(u, "?trace=") {
		t.Errorf("URL shape unexpected: %q", u)
	}
	// Body: random 8-char name + region from the allowlist.
	if !strings.Contains(b, `"name":"`) || strings.Contains(b, "{{") {
		t.Errorf("Body shape unexpected: %q", b)
	}
	region := ""
	for _, r := range []string{"us", "eu", "ap"} {
		if strings.Contains(b, `"region":"`+r+`"`) {
			region = r
			break
		}
	}
	if region == "" {
		t.Errorf("region not one of us/eu/ap: %q", b)
	}

	// Calling Render twice must yield different values for random pieces.
	u2, _, _ := c.Render()
	if u == u2 {
		// Could happen with astronomically low probability; retry once.
		u2, _, _ = c.Render()
		if u == u2 {
			t.Errorf("two consecutive renders produced identical URLs: %q", u)
		}
	}
}

func TestLoadFromReader_parsesStream(t *testing.T) {
	src := strings.NewReader(`
		{"Weight": 1, "Method": "get",  "URL": "http://example.com/a", "Body": ""}
		{"Weight": 3, "Method": "post", "URL": "http://example.com/b", "Body": "x", "Type": "rest"}
	`)
	prof, err := LoadFromReader(src)
	if err != nil {
		t.Fatalf("LoadFromReader: %v", err)
	}
	if got, want := len(prof.calls), 2; got != want {
		t.Fatalf("calls=%d, want %d", got, want)
	}
	if prof.calls[0].Method != "GET" {
		t.Errorf("Method not upper-cased: %q", prof.calls[0].Method)
	}
	if prof.totalWeight != 4 {
		t.Errorf("totalWeight=%v, want 4", prof.totalWeight)
	}
}

func TestLoadFromReader_parsesArray(t *testing.T) {
	src := strings.NewReader(`[
		{"Weight": 1, "Method": "get",  "URL": "http://example.com/a", "Body": ""},
		{"Weight": 3, "Method": "post", "URL": "http://example.com/b", "Body": "x", "Type": "rest"}
	]`)
	prof, err := LoadFromReader(src)
	if err != nil {
		t.Fatalf("LoadFromReader(array): %v", err)
	}
	if got, want := len(prof.calls), 2; got != want {
		t.Fatalf("calls=%d, want %d", got, want)
	}
	if prof.calls[0].Method != "GET" {
		t.Errorf("Method not upper-cased: %q", prof.calls[0].Method)
	}
	if prof.calls[1].Type != "REST" {
		t.Errorf("Type not upper-cased: %q", prof.calls[1].Type)
	}
	if prof.totalWeight != 4 {
		t.Errorf("totalWeight=%v, want 4", prof.totalWeight)
	}
	if prof.calls[0].randomWeight != 1 || prof.calls[1].randomWeight != 4 {
		t.Errorf("cumulative weights = %v, %v; want 1, 4",
			prof.calls[0].randomWeight, prof.calls[1].randomWeight)
	}
}

// A single-element array is a common shape too (e.g. a generated profile that
// happens to have one call); it must not be confused with the stream form.
func TestLoadFromReader_singleElementArray(t *testing.T) {
	prof, err := LoadFromReader(strings.NewReader(`[{"Weight":2,"Method":"GET","URL":"http://x/"}]`))
	if err != nil {
		t.Fatalf("LoadFromReader: %v", err)
	}
	if len(prof.calls) != 1 || prof.calls[0].URL != "http://x/" {
		t.Fatalf("unexpected calls: %+v", prof.calls)
	}
}

// Go's encoding/json matches field names case-insensitively, so the lowercase
// keys an agent is likely to emit must load just like the documented form.
func TestLoadFromReader_lowercaseKeys(t *testing.T) {
	prof, err := LoadFromReader(strings.NewReader(
		`[{"weight":1,"method":"get","url":"http://x/","body":"b","type":"rest"}]`))
	if err != nil {
		t.Fatalf("LoadFromReader: %v", err)
	}
	c := prof.calls[0]
	if c.Method != "GET" || c.URL != "http://x/" || c.Body != "b" || c.Type != "REST" {
		t.Errorf("lowercase keys not parsed: %+v", c)
	}
}

func TestLoadFromReader_emptyArray(t *testing.T) {
	_, err := LoadFromReader(strings.NewReader(`[]`))
	if err == nil || !strings.Contains(err.Error(), "no calls") {
		t.Fatalf("expected 'no calls' error for empty array, got %v", err)
	}
}

func TestLoadFromReader_malformedArray(t *testing.T) {
	if _, err := LoadFromReader(strings.NewReader(`[{"Weight":1,"URL":"http://x/"`)); err == nil {
		t.Fatal("expected error on truncated array")
	}
}

// Array and stream forms must be interchangeable through the file loader too.
func TestLoadFromFile_parsesArray(t *testing.T) {
	p := writeTempProfile(t, `[
		{"Weight": 1, "Method": "GET", "URL": "http://example.com/a"},
		{"Weight": 1, "Method": "GET", "URL": "http://example.com/b"}
	]`)
	prof, err := LoadFromFile(p)
	if err != nil {
		t.Fatalf("LoadFromFile(array): %v", err)
	}
	if len(prof.calls) != 2 {
		t.Fatalf("calls=%d, want 2", len(prof.calls))
	}
}

func TestLoadFromReader_empty(t *testing.T) {
	_, err := LoadFromReader(strings.NewReader(""))
	if err == nil || !strings.Contains(err.Error(), "no calls") {
		t.Fatalf("expected 'no calls' error, got %v", err)
	}
}

func TestSingleCall_buildsOneCallProfileWithTemplating(t *testing.T) {
	prof, err := SingleCall("post", "http://x/users/{{ randInt 1000 }}", `{"id":"{{ uuid }}"}`, "rest",
		map[string]string{"Authorization": "Bearer t"})
	if err != nil {
		t.Fatalf("SingleCall: %v", err)
	}
	if len(prof.calls) != 1 {
		t.Fatalf("calls=%d, want 1", len(prof.calls))
	}
	c := prof.calls[0]
	if c.Method != "POST" {
		t.Errorf("Method=%q, want POST (upper-cased)", c.Method)
	}
	if c.Type != "REST" {
		t.Errorf("Type=%q, want REST (upper-cased)", c.Type)
	}
	if c.Headers["Authorization"] != "Bearer t" {
		t.Errorf("Authorization header missing: %v", c.Headers)
	}
	if c.urlTmpl == nil || c.bodyTmpl == nil {
		t.Fatal("templates should be compiled for {{ }} fields")
	}
	u, b, err := c.Render()
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if strings.Contains(u, "{{") || strings.Contains(b, "{{") {
		t.Errorf("templates not expanded: url=%q body=%q", u, b)
	}
	if !strings.HasPrefix(u, "http://x/users/") {
		t.Errorf("unexpected URL: %q", u)
	}
}

func TestSingleCall_rejectsBadTemplate(t *testing.T) {
	if _, err := SingleCall("GET", "http://x/{{ unknownFunc }}", "", "", nil); err == nil {
		t.Fatal("expected template parse error from SingleCall")
	}
}

func TestCall_RenderTemplateParseError(t *testing.T) {
	p := writeTempProfile(t, `{"Weight":1,"Method":"GET","URL":"http://x/{{ unknownFunc }}","Body":""}`)
	if _, err := LoadFromFile(p); err == nil {
		t.Fatal("expected template parse error")
	}
}

func TestNextCall_returnsCallPointerForRecording(t *testing.T) {
	p := writeTempProfile(t, `{"Weight":1,"Method":"GET","URL":"http://x/","Body":""}`)
	prof, err := LoadFromFile(p)
	if err != nil {
		t.Fatal(err)
	}
	call := prof.NextCall()
	call.Record(1_500_000_000) // 1.5s
	call.Record(2_500_000_000) // 2.5s
	if got := call.count.Load(); got != 2 {
		t.Errorf("count=%d, want 2", got)
	}
	if got := call.totalTimeNs.Load(); got != 4_000_000_000 {
		t.Errorf("totalTimeNs=%d, want 4e9", got)
	}
	if s := call.String(); !strings.Contains(s, "Total Call: 2") || !strings.Contains(s, "2.0000s") {
		t.Errorf("unexpected String: %q", s)
	}
}

func TestNormalizeType_preservesCustomCasing(t *testing.T) {
	prof, err := LoadFromReader(strings.NewReader(`[
		{"Weight":1,"Method":"POST","URL":"http://x/a","Body":"<a/>","Type":"application/xml"},
		{"Weight":1,"Method":"POST","URL":"http://x/b","Body":"a=1","Type":"www"},
		{"Weight":1,"Method":"POST","URL":"http://x/c","Body":"{}","Type":"multipart/form-data; boundary=AbCdEf"}
	]`))
	if err != nil {
		t.Fatalf("LoadFromReader: %v", err)
	}
	want := []string{"application/xml", "WWW", "multipart/form-data; boundary=AbCdEf"}
	for i, w := range want {
		if got := prof.Calls()[i].Type; got != w {
			t.Errorf("call[%d].Type = %q; want %q", i, got, w)
		}
	}
}

func TestLoadFromReader_rejectsMissingMethodOrURL(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"missing method", `[{"Weight":1,"URL":"http://x/"}]`},
		{"missing url", `[{"Weight":1,"Method":"GET"}]`},
		{"trailing garbage after array", `[{"Weight":1,"Method":"GET","URL":"http://x/"}] {"extra":1}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := LoadFromReader(strings.NewReader(tc.body)); err == nil {
				t.Errorf("expected error for %s", tc.name)
			}
		})
	}
}

func TestCall_RenderHeaderTemplates(t *testing.T) {
	prof, err := SingleCall("GET", "http://x/", "", "", map[string]string{
		"X-Trace-Id": "{{ uuid }}",
		"X-Static":   "fixed",
	})
	if err != nil {
		t.Fatalf("SingleCall: %v", err)
	}
	c := prof.NextCall()
	h1, err := c.RenderHeaders()
	if err != nil {
		t.Fatalf("RenderHeaders: %v", err)
	}
	h2, err := c.RenderHeaders()
	if err != nil {
		t.Fatalf("RenderHeaders 2: %v", err)
	}
	if h1["X-Static"] != "fixed" || strings.Contains(h1["X-Trace-Id"], "{{") {
		t.Errorf("unexpected headers: %v", h1)
	}
	if h1["X-Trace-Id"] == h2["X-Trace-Id"] {
		t.Errorf("expected distinct UUID header values, got %q twice", h1["X-Trace-Id"])
	}
	// Bad header template fails at load time.
	if _, err := SingleCall("GET", "http://x/", "", "", map[string]string{"X-Bad": "{{ nope }}"}); err == nil {
		t.Fatal("expected error for invalid header template")
	}
}

func TestCall_RenderInvalidRandArgsReturnErrorInsteadOfPanic(t *testing.T) {
	for _, raw := range []string{
		"http://x/{{ randInt 0 }}",
		"http://x/{{ randInt -5 }}",
		"http://x/{{ randIntRange 10 10 }}",
		"http://x/{{ randIntRange 10 5 }}",
	} {
		prof, err := SingleCall("GET", raw, "", "", nil)
		if err != nil {
			t.Fatalf("SingleCall(%q): %v", raw, err)
		}
		if _, _, err := prof.NextCall().Render(); err == nil {
			t.Errorf("Render(%q) = nil; want error", raw)
		}
	}
}

func TestTemplates_envAndSeq(t *testing.T) {
	t.Setenv("HAMMER_TEST_TOKEN", "secret-42")
	prof, err := SingleCall("GET", "http://x/items/{{ seq }}", "", "", map[string]string{
		"Authorization": "Bearer {{ env \"HAMMER_TEST_TOKEN\" }}",
	})
	if err != nil {
		t.Fatalf("SingleCall: %v", err)
	}
	c := prof.NextCall()
	u1, _, err := c.Render()
	if err != nil {
		t.Fatalf("Render 1: %v", err)
	}
	u2, _, err := c.Render()
	if err != nil {
		t.Fatalf("Render 2: %v", err)
	}
	if u1 == u2 || !strings.HasPrefix(u1, "http://x/items/") || !strings.HasPrefix(u2, "http://x/items/") {
		t.Errorf("expected distinct monotonic seq URLs, got %q and %q", u1, u2)
	}
	hdrs, err := c.RenderHeaders()
	if err != nil {
		t.Fatalf("RenderHeaders: %v", err)
	}
	if hdrs["Authorization"] != "Bearer secret-42" {
		t.Errorf("Authorization = %q; want Bearer secret-42", hdrs["Authorization"])
	}
}

func TestProfile_nameErrorsLatenciesAndDefaultHeaders(t *testing.T) {
	prof, err := LoadFromReader(strings.NewReader(`[
		{"Name":"get-users","Weight":3,"Method":"GET","URL":"http://x/users","Headers":{"authorization":"Bearer per-call"}},
		{"Name":"create-user","Weight":1,"Method":"POST","URL":"http://x/users","Body":"{}"}
	]`))
	if err != nil {
		t.Fatalf("LoadFromReader: %v", err)
	}
	if prof.TotalWeight() != 4 {
		t.Errorf("TotalWeight = %v; want 4", prof.TotalWeight())
	}
	if err := prof.ApplyDefaultHeaders(map[string]string{
		"Authorization": "Bearer global",
		"X-Trace":       "{{ uuid }}",
	}); err != nil {
		t.Fatalf("ApplyDefaultHeaders: %v", err)
	}
	h0, err := prof.Calls()[0].RenderHeaders()
	if err != nil {
		t.Fatal(err)
	}
	if h0["authorization"] != "Bearer per-call" {
		t.Errorf("per-call header was overwritten: %v", h0)
	}
	if h0["X-Trace"] == "" || strings.Contains(h0["X-Trace"], "{{") {
		t.Errorf("default templated header not expanded on call 0: %v", h0)
	}
	h1, err := prof.Calls()[1].RenderHeaders()
	if err != nil {
		t.Fatal(err)
	}
	if h1["Authorization"] != "Bearer global" {
		t.Errorf("global default header missing on call 1: %v", h1)
	}

	c := prof.Calls()[0]
	c.Record(10_000_000)
	c.RecordError()
	if c.Count() != 1 || c.Errors() != 1 || c.LatencySnapshot().Count != 1 {
		t.Errorf("unexpected call stats: count=%d errs=%d lats=%+v", c.Count(), c.Errors(), c.LatencySnapshot())
	}
	if s := c.String(); !strings.Contains(s, "get-users") || !strings.Contains(s, "Errors: 1") {
		t.Errorf("String missing name or errors: %q", s)
	}
}

func TestDataPoolAndFileTemplates(t *testing.T) {
	ClearFilePoolCache()
	dir := t.TempDir()

	csvPath := filepath.Join(dir, "users.csv")
	if err := os.WriteFile(csvPath, []byte("user_id,token\nu1,tok1\nu2,tok2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dp, err := LoadDataCSV(csvPath)
	if err != nil {
		t.Fatalf("LoadDataCSV: %v", err)
	}
	if dp.Len() != 2 {
		t.Fatalf("dp.Len() = %d; want 2", dp.Len())
	}

	linesPath := filepath.Join(dir, "ids.txt")
	if err := os.WriteFile(linesPath, []byte("item-a\n\nitem-b\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	prof, err := SingleCall("POST",
		`http://x/users/{{ data "user_id" }}/{{ nextFile "`+filepath.ToSlash(linesPath)+`" }}`,
		`{"pick":"{{ pickFile "`+filepath.ToSlash(linesPath)+`" }}"`,
		"REST",
		map[string]string{"Authorization": `Bearer {{ data "token" }}`},
	)
	if err != nil {
		t.Fatalf("SingleCall: %v", err)
	}
	prof.SetDataPool(dp)

	c := prof.NextCall()
	u1, b1, h1, err := c.RenderRequest(prof.NextDataRow())
	if err != nil {
		t.Fatalf("RenderRequest 1: %v", err)
	}
	u2, _, h2, err := c.RenderRequest(prof.NextDataRow())
	if err != nil {
		t.Fatalf("RenderRequest 2: %v", err)
	}
	if u1 != "http://x/users/u1/item-a" || h1[0].Value != "Bearer tok1" {
		t.Errorf("row 1 mismatch: url=%q hdrs=%+v", u1, h1)
	}
	if u2 != "http://x/users/u2/item-b" || h2[0].Value != "Bearer tok2" {
		t.Errorf("row 2 mismatch: url=%q hdrs=%+v", u2, h2)
	}
	if !strings.Contains(b1, "item-a") && !strings.Contains(b1, "item-b") {
		t.Errorf("pickFile body unexpected: %q", b1)
	}
}

func TestCall_expectStatusValidation(t *testing.T) {
	prof, err := LoadFromReader(strings.NewReader(`[{"Weight":1,"Method":"GET","URL":"http://x/","ExpectStatus":[200,204]}]`))
	if err != nil {
		t.Fatal(err)
	}
	c := prof.Calls()[0]
	if handled, ok := c.AcceptsStatus(204); !handled || !ok {
		t.Errorf("AcceptsStatus(204) = %v,%v; want true,true", handled, ok)
	}
	if handled, ok := c.AcceptsStatus(201); !handled || ok {
		t.Errorf("AcceptsStatus(201) = %v,%v; want true,false", handled, ok)
	}
	if _, err := LoadFromReader(strings.NewReader(`[{"Weight":1,"Method":"GET","URL":"http://x/","ExpectStatus":[999]}]`)); err == nil {
		t.Error("expected error for invalid ExpectStatus 999")
	}
}
