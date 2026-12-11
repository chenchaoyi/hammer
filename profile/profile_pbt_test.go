package profile

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/quick"
)

// TestPBT_LoadArrayVsStreamEquivalence verifies that loading any randomly
// generated profile produces identical normalized Calls whether encoded as a
// JSON array or a concatenated JSON object stream.
func TestPBT_LoadArrayVsStreamEquivalence(t *testing.T) {
	rng := rand.New(rand.NewPCG(10101, 20202))
	methods := []string{"GET", "get", " POST ", "PUT", "PATCH", "DELETE", "HEAD"}
	types := []string{"", "REST", "rest", "WWW", "www", "application/xml", "text/plain; charset=UTF-8"}

	for iter := 0; iter < 100; iter++ {
		nCalls := 1 + rng.IntN(10)
		rawCalls := make([]map[string]any, 0, nCalls)
		for i := 0; i < nCalls; i++ {
			hdrs := map[string]string{}
			nHdr := rng.IntN(4)
			for h := 0; h < nHdr; h++ {
				hdrs[fmt.Sprintf("X-Key-%d", h)] = fmt.Sprintf("val-%d", rng.IntN(100))
			}
			c := map[string]any{
				"Name":   fmt.Sprintf("  call-%d  ", i),
				"Weight": float32(1+rng.IntN(100)) / 10.0,
				"Method": methods[rng.IntN(len(methods))],
				"URL":    fmt.Sprintf("  http://example.com/p/%d?a=%d  ", i, rng.IntN(50)),
				"Body":   fmt.Sprintf(`{"n":%d}`, rng.IntN(1000)),
				"Type":   types[rng.IntN(len(types))],
			}
			if len(hdrs) > 0 {
				c["Headers"] = hdrs
			}
			if rng.IntN(2) == 0 {
				c["ExpectStatus"] = []int{200, 201}
			}
			rawCalls = append(rawCalls, c)
		}

		arrBytes, err := json.Marshal(rawCalls)
		if err != nil {
			t.Fatalf("iter %d marshal array: %v", iter, err)
		}
		var streamBuf bytes.Buffer
		for _, rc := range rawCalls {
			b, err := json.Marshal(rc)
			if err != nil {
				t.Fatalf("iter %d marshal obj: %v", iter, err)
			}
			streamBuf.Write(b)
			streamBuf.WriteByte('\n')
		}

		pArr, err := LoadFromReader(bytes.NewReader(arrBytes))
		if err != nil {
			t.Fatalf("iter %d LoadFromReader(array): %v", iter, err)
		}
		pStream, err := LoadFromReader(bytes.NewReader(streamBuf.Bytes()))
		if err != nil {
			t.Fatalf("iter %d LoadFromReader(stream): %v", iter, err)
		}

		if len(pArr.Calls()) != len(pStream.Calls()) {
			t.Fatalf("iter %d call count mismatch: %d vs %d", iter, len(pArr.Calls()), len(pStream.Calls()))
		}
		if math.Abs(float64(pArr.TotalWeight()-pStream.TotalWeight())) > 1e-4 {
			t.Fatalf("iter %d totalWeight mismatch: %v vs %v", iter, pArr.TotalWeight(), pStream.TotalWeight())
		}
		for i := range pArr.Calls() {
			a, b := pArr.Calls()[i], pStream.Calls()[i]
			if a.Name != b.Name || a.Method != b.Method || a.URL != b.URL || a.Body != b.Body || a.Type != b.Type {
				t.Fatalf("iter %d call[%d] field mismatch: %+v vs %+v", iter, i, a, b)
			}
			if (a.StaticURL() == nil) != (b.StaticURL() == nil) {
				t.Fatalf("iter %d call[%d] StaticURL nil mismatch", iter, i)
			}
			if len(a.StaticHeaders()) != len(b.StaticHeaders()) {
				t.Fatalf("iter %d call[%d] StaticHeaders len mismatch", iter, i)
			}
			for j := range a.StaticHeaders() {
				if a.StaticHeaders()[j] != b.StaticHeaders()[j] {
					t.Fatalf("iter %d call[%d] header[%d] mismatch: %v vs %v", iter, i, j, a.StaticHeaders()[j], b.StaticHeaders()[j])
				}
			}
		}
	}
}

// TestPBT_NextCallWeightDistribution verifies NextCall never returns nil and
// converges to the declared weights across random multi-call profiles.
func TestPBT_NextCallWeightDistribution(t *testing.T) {
	rng := rand.New(rand.NewPCG(424242, 999))

	for iter := 0; iter < 30; iter++ {
		n := 1 + rng.IntN(6)
		p := &Profile{}
		weights := make([]float64, n)
		var totalW float64
		for i := 0; i < n; i++ {
			w := float32(1 + rng.IntN(20))
			weights[i] = float64(w)
			totalW += float64(w)
			if err := p.add(&Call{
				Name:   fmt.Sprintf("c%d", i),
				Weight: w,
				Method: "GET",
				URL:    fmt.Sprintf("http://example.com/%d", i),
			}); err != nil {
				t.Fatalf("iter %d add: %v", iter, err)
			}
		}

		const draws = 20000
		counts := make(map[*Call]int, n)
		for d := 0; d < draws; d++ {
			c := p.NextCall()
			if c == nil {
				t.Fatalf("iter %d NextCall returned nil", iter)
			}
			counts[c]++
		}
		for i, c := range p.Calls() {
			want := weights[i] / totalW
			got := float64(counts[c]) / float64(draws)
			if math.Abs(got-want) > 0.025 {
				t.Fatalf("iter %d call %d: observed freq %.4f, want %.4f (diff > 2.5%%)", iter, i, got, want)
			}
		}
	}

	// Adversarial weights: NaN, +Inf, -Inf, 0, negative must all be rejected by add().
	for _, badW := range []float32{0, -1, float32(math.NaN()), float32(math.Inf(1)), float32(math.Inf(-1))} {
		p := &Profile{}
		err := p.add(&Call{Weight: badW, Method: "GET", URL: "http://example.com"})
		if err == nil {
			t.Errorf("expected non-finite/non-positive weight %v to be rejected, got nil error", badW)
		}
	}
}

// TestPBT_UUIDv4FormatAndUniqueness verifies newUUIDv4 obeys RFC 4122 v4 on
// thousands of generated samples.
func TestPBT_UUIDv4FormatAndUniqueness(t *testing.T) {
	seen := make(map[string]struct{}, 2000)
	for i := 0; i < 2000; i++ {
		u := newUUIDv4()
		if len(u) != 36 {
			t.Fatalf("uuid %q has len %d, want 36", u, len(u))
		}
		for idx, ch := range u {
			switch idx {
			case 8, 13, 18, 23:
				if ch != '-' {
					t.Fatalf("uuid %q missing hyphen at %d", u, idx)
				}
			case 14:
				if ch != '4' {
					t.Fatalf("uuid %q version char=%q, want '4'", u, ch)
				}
			case 19:
				if ch != '8' && ch != '9' && ch != 'a' && ch != 'b' {
					t.Fatalf("uuid %q variant char=%q, want 8/9/a/b", u, ch)
				}
			default:
				if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f')) {
					t.Fatalf("uuid %q invalid lowercase hex char %q at %d", u, ch, idx)
				}
			}
		}
		if _, dup := seen[u]; dup {
			t.Fatalf("duplicate uuid %q generated in 2000 draws", u)
		}
		seen[u] = struct{}{}
	}
}

// TestPBT_TemplateHelpers uses testing/quick to verify template helper bounds,
// error handling, and overflow safety.
func TestPBT_TemplateHelpers(t *testing.T) {
	// 1. randString bounds and alphabet.
	if err := quick.Check(func(n int8) bool {
		k := int(n)
		s := randString(k)
		if k <= 0 {
			return s == ""
		}
		if len(s) != k {
			return false
		}
		for i := 0; i < len(s); i++ {
			if !strings.ContainsRune(alnum, rune(s[i])) {
				return false
			}
		}
		return true
	}, &quick.Config{MaxCount: 500}); err != nil {
		t.Fatalf("randString property failed: %v", err)
	}

	// 2. randInt bounds & rejection of n <= 0.
	randIntFn := tmplFuncs["randInt"].(func(int) (int, error))
	if err := quick.Check(func(n int16) bool {
		v, err := randIntFn(int(n))
		if n <= 0 {
			return err != nil
		}
		return err == nil && v >= 0 && v < int(n)
	}, &quick.Config{MaxCount: 500}); err != nil {
		t.Fatalf("randInt property failed: %v", err)
	}

	// 3. randIntRange bounds & overflow safety (including extreme int ranges!).
	randIntRangeFn := tmplFuncs["randIntRange"].(func(int, int) (int, error))
	if err := quick.Check(func(lo, hi int) bool {
		v, err := randIntRangeFn(lo, hi)
		if hi <= lo {
			return err != nil
		}
		return err == nil && v >= lo && v < hi
	}, &quick.Config{MaxCount: 1000}); err != nil {
		t.Fatalf("randIntRange property failed: %v", err)
	}
	// Explicit signed-overflow probe: hi - lo overflows int64!
	if v, err := randIntRangeFn(math.MinInt/2-10, math.MaxInt/2+10); err != nil {
		t.Fatalf("randIntRange wide signed range errored: %v", err)
	} else if v < math.MinInt/2-10 || v >= math.MaxInt/2+10 {
		t.Fatalf("randIntRange wide signed range out of bounds: %d", v)
	}

	// 4. rewriteDataCalls never panics and preserves literal non-template text.
	if err := quick.Check(func(prefix, suffix string) bool {
		if strings.Contains(prefix, "{{") || strings.Contains(suffix, "{{") {
			return true
		}
		in := prefix + `{{ data "col" }}` + suffix
		out := rewriteDataCalls(in)
		return strings.HasPrefix(out, prefix) && strings.HasSuffix(out, suffix) && strings.Contains(out, `.Data "col"`)
	}, &quick.Config{MaxCount: 300}); err != nil {
		t.Fatalf("rewriteDataCalls property failed: %v", err)
	}
}

// TestPBT_HeaderPrecedenceAndMultiValue verifies per-call header precedence
// (case-insensitive) over CLI default headers and multi-value preservation.
func TestPBT_HeaderPrecedenceAndMultiValue(t *testing.T) {
	rng := rand.New(rand.NewPCG(7777, 8888))
	keyPool := []string{"X-Alpha", "x-alpha", "X-Beta", "X-Gamma", "Host", "Content-Type", "X-Tag"}

	for iter := 0; iter < 150; iter++ {
		callHdrs := map[string]string{}
		nCall := rng.IntN(4)
		for i := 0; i < nCall; i++ {
			k := keyPool[rng.IntN(len(keyPool))]
			callHdrs[k] = fmt.Sprintf("call-%d", i)
		}
		var defaults []HeaderKV
		nDef := 1 + rng.IntN(6)
		for i := 0; i < nDef; i++ {
			k := keyPool[rng.IntN(len(keyPool))]
			defaults = append(defaults, HeaderKV{Key: k, Value: fmt.Sprintf("def-%d", i)})
		}

		p, err := SingleCall("POST", "http://example.com/test", `{}`, "REST", callHdrs)
		if err != nil {
			t.Fatalf("iter %d SingleCall: %v", iter, err)
		}
		if err := p.ApplyDefaultHeaderList(defaults); err != nil {
			t.Fatalf("iter %d ApplyDefaultHeaderList: %v", iter, err)
		}
		c := p.Calls()[0]
		_, _, gotList, err := c.RenderRequest(nil)
		if err != nil {
			t.Fatalf("iter %d RenderRequest: %v", iter, err)
		}

		// StaticHeaders must equal RenderRequest headers when there are no templates.
		staticList := c.StaticHeaders()
		if len(staticList) != len(gotList) {
			t.Fatalf("iter %d StaticHeaders len=%d != RenderRequest len=%d", iter, len(staticList), len(gotList))
		}
		for i := range staticList {
			if staticList[i] != gotList[i] {
				t.Fatalf("iter %d header[%d] mismatch: %v vs %v", iter, i, staticList[i], gotList[i])
			}
		}

		// Check case-insensitive precedence: any key present in callHdrs must NEVER
		// have a "def-" value added by ApplyDefaultHeaderList.
		callLower := map[string]bool{}
		for k := range callHdrs {
			callLower[strings.ToLower(k)] = true
		}
		for _, kv := range gotList {
			if callLower[strings.ToLower(kv.Key)] && strings.HasPrefix(kv.Value, "def-") {
				t.Fatalf("iter %d default header %v overrode per-call header", iter, kv)
			}
		}
		// Any default key NOT present in callHdrs must appear with ALL its values in order.
		wantDefCount := 0
		for _, kv := range defaults {
			if !callLower[strings.ToLower(kv.Key)] {
				wantDefCount++
			}
		}
		gotDefCount := 0
		for _, kv := range gotList {
			if strings.HasPrefix(kv.Value, "def-") {
				gotDefCount++
			}
		}
		if gotDefCount != wantDefCount {
			t.Fatalf("iter %d default header count=%d, want %d (got=%v)", iter, gotDefCount, wantDefCount, gotList)
		}
	}
}

// TestPBT_DataPoolRowCorrelation verifies that URL, Body, and Header rendering
// for one request always see the exact same CSV row, even under concurrent load.
func TestPBT_DataPoolRowCorrelation(t *testing.T) {
	rng := rand.New(rand.NewPCG(5555, 6666))
	nRows := 5 + rng.IntN(25)

	var buf bytes.Buffer
	cw := csv.NewWriter(&buf)
	_ = cw.Write([]string{"id", "token", "tag"})
	for i := 0; i < nRows; i++ {
		_ = cw.Write([]string{
			fmt.Sprintf("u%03d", i),
			fmt.Sprintf("tok-%03d", i),
			fmt.Sprintf("tag,quoted-%03d", i),
		})
	}
	cw.Flush()

	dp, err := LoadDataCSVFromReader(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("LoadDataCSVFromReader: %v", err)
	}
	if dp.Len() != nRows {
		t.Fatalf("dp.Len()=%d, want %d", dp.Len(), nRows)
	}

	p, err := SingleCall("POST",
		`http://example.com/users/{{ data "id" }}`,
		`{"id":"{{ data "id" }}","tag":"{{ data "tag" }}"}`,
		"REST",
		map[string]string{"X-Token": `{{ data "token" }}`},
	)
	if err != nil {
		t.Fatalf("SingleCall: %v", err)
	}
	p.SetDataPool(dp)
	c := p.Calls()[0]

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				row := p.NextDataRow()
				u, body, hdrs, err := c.RenderRequest(row)
				if err != nil {
					t.Errorf("RenderRequest: %v", err)
					return
				}
				id := row["id"]
				if !strings.HasSuffix(u, "/"+id) {
					t.Errorf("URL %q does not match row id %q", u, id)
				}
				if !strings.Contains(body, `"id":"`+id+`"`) || !strings.Contains(body, row["tag"]) {
					t.Errorf("Body %q does not match row %v", body, row)
				}
				if len(hdrs) != 1 || hdrs[0].Value != row["token"] {
					t.Errorf("Header %v does not match row token %q", hdrs, row["token"])
				}
			}
		}()
	}
	wg.Wait()
}

// TestPBT_FastTemplateMatchesStdTemplate is a differential property test proving
// that the reflection-free fastTemplate produces byte-identical output and errors
// to Go's text/template across deterministic helpers, honors range/format
// invariants for randomized helpers, and cleanly falls back to text/template for
// advanced syntax (trim markers, pipelines, conditionals, comments).
func TestPBT_FastTemplateMatchesStdTemplate(t *testing.T) {
	t.Setenv("HAMMER_PBT_ENV_A", "alpha-123")
	t.Setenv("HAMMER_PBT_ENV_B", "beta/val=42")

	lineFile := filepath.Join(t.TempDir(), "lines.txt")
	if err := os.WriteFile(lineFile, []byte("only-line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ClearFilePoolCache()
	t.Cleanup(ClearFilePoolCache)

	row := map[string]string{
		"user":  "alice",
		"token": "tok-xyz",
		"empty": "",
	}
	rng := rand.New(rand.NewPCG(4242, 9999))

	deterministicFrags := []string{
		"plain/",
		`{"k":"v"}`,
		`{{ env "HAMMER_PBT_ENV_A" }}`,
		`{{ env "HAMMER_PBT_ENV_B" }}`,
		`{{ env "HAMMER_PBT_MISSING_ENV" }}`,
		`{{ data "user" }}`,
		`{{ data "token" }}`,
		`{{ data "empty" }}`,
		`{{ pickOne "solo" }}`,
		`{{ pickOne }}`,
		`{{ randString 0 }}`,
		`{{ randInt 1 }}`,
		`{{ randIntRange -5 -4 }}`,
		`{{ randIntRange 42 43 }}`,
		fmt.Sprintf(`{{ pickFile %q }}`, lineFile),
		fmt.Sprintf(`{{ nextFile %q }}`, lineFile),
		`{{ pickOne "has }} braces" }}`,
	}

	// 1. Differential equivalence: fastTemplate vs text/template on 200 random compositions.
	for iter := 0; iter < 200; iter++ {
		n := 1 + rng.IntN(6)
		var sb strings.Builder
		hasAction := false
		for i := 0; i < n; i++ {
			frag := deterministicFrags[rng.IntN(len(deterministicFrags))]
			if strings.Contains(frag, "{{") {
				hasAction = true
			}
			sb.WriteString(frag)
		}
		if !hasAction {
			sb.WriteString(`{{ data "user" }}`)
		}
		text := sb.String()
		ct, err := compileTemplate("pbt", text)
		if err != nil {
			t.Fatalf("iter %d compileTemplate(%q): %v", iter, text, err)
		}
		if ct == nil || ct.fast == nil {
			t.Fatalf("iter %d expected fastTemplate for %q", iter, text)
		}
		var fastBuf, stdBuf bytes.Buffer
		fastErr := ct.fast.execute(&fastBuf, row)
		stdErr := ct.std.Execute(&stdBuf, renderData{Row: row})
		if (fastErr != nil) != (stdErr != nil) {
			t.Fatalf("iter %d err mismatch for %q: fast=%v std=%v", iter, text, fastErr, stdErr)
		}
		if fastBuf.String() != stdBuf.String() {
			t.Fatalf("iter %d output mismatch for %q:\n  fast=%q\n  std =%q", iter, text, fastBuf.String(), stdBuf.String())
		}
	}

	// 2. Error equivalence on invalid runtime arguments.
	errCases := []struct {
		text string
		row  map[string]string
	}{
		{`{{ randInt 0 }}`, row},
		{`{{ randInt -3 }}`, row},
		{`{{ randIntRange 10 10 }}`, row},
		{`{{ randIntRange 10 5 }}`, row},
		{`{{ data "missing_col" }}`, row},
		{`{{ data "user" }}`, nil},
		{`{{ pickFile "/nonexistent/hammer-pbt-file.txt" }}`, row},
		{`{{ nextFile "/nonexistent/hammer-pbt-file.txt" }}`, row},
	}
	for _, tc := range errCases {
		ct, err := compileTemplate("err", tc.text)
		if err != nil {
			t.Fatalf("compileTemplate(%q): %v", tc.text, err)
		}
		if ct.fast == nil {
			t.Fatalf("expected fastTemplate for error case %q", tc.text)
		}
		var fastBuf, stdBuf bytes.Buffer
		fastErr := ct.fast.execute(&fastBuf, tc.row)
		stdErr := ct.std.Execute(&stdBuf, renderData{Row: tc.row})
		if fastErr == nil || stdErr == nil {
			t.Fatalf("expected both fast and std to fail for %q: fast=%v std=%v", tc.text, fastErr, stdErr)
		}
	}

	// 3. Randomized helpers execute via fast path and preserve format/range invariants.
	randTmpl := `{{ uuid }}|{{ seq }}|{{ now }}|{{ nowNano }}|{{ randInt 100 }}|{{ randIntRange -10 10 }}|{{ randString 80 }}|{{ pickOne "a" "b" "c" }}`
	ct, err := compileTemplate("rand", randTmpl)
	if err != nil || ct == nil || ct.fast == nil {
		t.Fatalf("expected fastTemplate for randomized helpers, err=%v ct=%+v", err, ct)
	}
	for i := 0; i < 50; i++ {
		out, err := execTemplate(ct, nil)
		if err != nil {
			t.Fatalf("execTemplate rand: %v", err)
		}
		parts := strings.Split(out, "|")
		if len(parts) != 8 {
			t.Fatalf("expected 8 parts, got %d (%q)", len(parts), out)
		}
		if len(parts[0]) != 36 || parts[0][14] != '4' {
			t.Fatalf("invalid uuid %q", parts[0])
		}
		if _, err := strconv.ParseInt(parts[1], 10, 64); err != nil {
			t.Fatalf("invalid seq %q", parts[1])
		}
		if v, err := strconv.Atoi(parts[4]); err != nil || v < 0 || v >= 100 {
			t.Fatalf("randInt out of range: %q", parts[4])
		}
		if v, err := strconv.Atoi(parts[5]); err != nil || v < -10 || v >= 10 {
			t.Fatalf("randIntRange out of range: %q", parts[5])
		}
		if len(parts[6]) != 80 {
			t.Fatalf("randString(80) len=%d", len(parts[6]))
		}
		if parts[7] != "a" && parts[7] != "b" && parts[7] != "c" {
			t.Fatalf("pickOne invalid: %q", parts[7])
		}
	}

	// 4. Advanced text/template syntax must fall back to std template cleanly.
	fallbackCases := []struct {
		text string
		want string
	}{
		{`x {{- pickOne "ok" -}} y`, "xoky"},
		{`{{ pickOne "hi" | printf "%s!" }}`, "hi!"},
		{`{{/* comment */}}ok`, "ok"},
		{`{{ if true }}yes{{ end }}`, "yes"},
		{`{{ .Data "user" }}`, "alice"},
	}
	for _, tc := range fallbackCases {
		ct, err := compileTemplate("fb", tc.text)
		if err != nil {
			t.Fatalf("compileTemplate(%q): %v", tc.text, err)
		}
		if ct.fast != nil {
			t.Errorf("expected fallback to text/template for %q, but got fastTemplate", tc.text)
		}
		got, err := execTemplate(ct, row)
		if err != nil || got != tc.want {
			t.Errorf("execTemplate(%q) = %q, %v; want %q", tc.text, got, err, tc.want)
		}
	}
}

func TestProfile_UTF8BOMAndHelperAPIs(t *testing.T) {
	// 1. UTF-8 BOM in JSON profile.
	bomJSON := "\xef\xbb\xbf" + `[{"Name":"bom","Weight":1,"Method":"GET","URL":"http://example.com/bom"}]`
	p, err := LoadFromReader(strings.NewReader(bomJSON))
	if err != nil || len(p.Calls()) != 1 || p.Calls()[0].Name != "bom" {
		t.Fatalf("BOM JSON profile failed: err=%v calls=%+v", err, p)
	}

	// 2. UTF-8 BOM in Excel-exported CSV data file.
	bomCSV := "\xef\xbb\xbfuser_id,token\r\n101,tok1\r\n"
	dp, err := LoadDataCSVFromReader(strings.NewReader(bomCSV))
	if err != nil || dp.Len() != 1 {
		t.Fatalf("BOM CSV failed: err=%v dp=%+v", err, dp)
	}
	row := dp.NextRow()
	if row["user_id"] != "101" || row["token"] != "tok1" {
		t.Fatalf("BOM CSV header not stripped: %+v", row)
	}

	// 3. Direct coverage of SingleCallWithHeaderList, ApplyDefaultAssertions,
	//    ApplyDefaultJSONAssertions, template flags, TotalTimeNs, and Print.
	p2, err := SingleCallWithHeaderList("POST", "http://example.com/{{ seq }}", `{"id":"{{ uuid }}"}`, "REST", []HeaderKV{
		{Key: "X-Tag", Value: "a"},
		{Key: "X-Tag", Value: "b"},
	})
	if err != nil {
		t.Fatal(err)
	}
	p2.ApplyDefaultAssertions("ok", "error")
	p2.ApplyDefaultJSONAssertions(map[string]string{"code": "0"})
	c := p2.Calls()[0]
	if !c.HasURLTemplate() || !c.HasBodyTemplate() || !c.HasBodyAssertions() {
		t.Fatalf("expected URL/body templates and body assertions to be true")
	}
	c.Record(1_500_000)
	if c.TotalTimeNs() != 1_500_000 {
		t.Fatalf("TotalTimeNs = %d", c.TotalTimeNs())
	}
	if out := p2.Print(); !strings.Contains(out, "Total Call: 1") {
		t.Fatalf("unexpected Print(): %s", out)
	}
}
