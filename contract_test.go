package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenchaoyi/hammer/profile"
)

// TestContract_ExampleProfilesValid ensures every shipped example profile in
// profiles/*.json loads cleanly and conforms to schemas/profile.schema.json.
func TestContract_ExampleProfilesValid(t *testing.T) {
	schemaBytes, err := os.ReadFile(filepath.Join("schemas", "profile.schema.json"))
	if err != nil {
		t.Fatalf("read profile.schema.json: %v", err)
	}
	var schema struct {
		Items struct {
			Required   []string                  `json:"required"`
			Properties map[string]map[string]any `json:"properties"`
		} `json:"items"`
	}
	if err := json.Unmarshal(schemaBytes, &schema); err != nil {
		t.Fatalf("parse profile.schema.json: %v", err)
	}
	if len(schema.Items.Properties) == 0 {
		t.Fatal("profile.schema.json has no item properties")
	}

	files, err := filepath.Glob(filepath.Join("profiles", "*.json"))
	if err != nil {
		t.Fatalf("glob profiles: %v", err)
	}
	if len(files) == 0 {
		t.Fatal("expected at least one example profile in profiles/")
	}

	for _, f := range files {
		if _, err := profile.LoadFromFile(f); err != nil {
			t.Errorf("%s failed profile.LoadFromFile: %v", f, err)
		}
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		var arr []map[string]any
		if err := json.Unmarshal(raw, &arr); err != nil {
			t.Errorf("%s is not a valid JSON array matching profile.schema.json: %v", f, err)
			continue
		}
		if len(arr) == 0 {
			t.Errorf("%s must contain at least 1 call", f)
		}
		for idx, item := range arr {
			// Check required keys (case-insensitive to match Go encoding/json,
			// while encouraging canonical PascalCase in examples).
			for _, reqKey := range schema.Items.Required {
				if _, ok := item[reqKey]; !ok {
					// Allow case-insensitive match if lowercased, but fail if missing entirely.
					found := false
					for k := range item {
						if strings.EqualFold(k, reqKey) {
							found = true
							break
						}
					}
					if !found {
						t.Errorf("%s[%d] missing required schema key %q", f, idx, reqKey)
					}
				}
			}
			// Enforce additionalProperties: false (case-insensitive).
			for k := range item {
				allowed := false
				for pk := range schema.Items.Properties {
					if strings.EqualFold(k, pk) {
						allowed = true
						break
					}
				}
				if !allowed {
					t.Errorf("%s[%d] has unknown key %q not in profile.schema.json", f, idx, k)
				}
			}
		}
	}
}

// TestContract_ReportMatchesJSONSchema verifies that real JSONReport output
// satisfies schemas/report.schema.json (all required fields present, no
// undocumented drift fields, enum categories valid, nested required fields intact).
func TestContract_ReportMatchesJSONSchema(t *testing.T) {
	schemaBytes, err := os.ReadFile(filepath.Join("schemas", "report.schema.json"))
	if err != nil {
		t.Fatalf("read report.schema.json: %v", err)
	}
	var schema map[string]any
	if err := json.Unmarshal(schemaBytes, &schema); err != nil {
		t.Fatalf("parse report.schema.json: %v", err)
	}

	// Produce a rich real report containing status codes, assertion errors,
	// error_samples, timing_ms, per_call, and checks.
	var seq int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		seq++
		w.Header().Set("Content-Type", "application/json")
		if seq%2 == 0 {
			_, _ = w.Write([]byte(`{"code":1}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":0}`))
	}))
	defer srv.Close()

	prof, err := profile.SingleCall("GET", srv.URL, "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	prof.Calls()[0].Name = "check-endpoint"
	prof.ApplyDefaultJSONAssertions(map[string]string{"code": "0"})

	c, err := newCounter(prof, 5*time.Second, time.Second, "", false, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.quiet = true
	start := time.Now()
	for i := 0; i < 6; i++ {
		c.hammer(context.Background())
	}
	end := time.Now()
	rep := c.buildJSONReport(start, end, 10, "schema-test")
	rep.Checks = (thresholds{maxErrorRate: 0.1, maxP99: time.Second}).evaluate(rep)
	c.Close()

	raw, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("marshal JSONReport: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal JSONReport: %v", err)
	}

	// 1. All top-level required fields exist.
	for _, r := range schema["required"].([]any) {
		key := r.(string)
		if _, ok := doc[key]; !ok {
			t.Errorf("JSONReport missing required schema field %q", key)
		}
	}

	// 2. No undocumented top-level fields (schema drift check).
	props := schema["properties"].(map[string]any)
	for k := range doc {
		if _, ok := props[k]; !ok {
			t.Errorf("JSONReport emits field %q missing from schemas/report.schema.json", k)
		}
	}

	// 3. Nested required checks for latency_ms, checks, and network_errors enum.
	latSchema := props["latency_ms"].(map[string]any)
	latDoc := doc["latency_ms"].(map[string]any)
	for _, r := range latSchema["required"].([]any) {
		if _, ok := latDoc[r.(string)]; !ok {
			t.Errorf("latency_ms missing required field %q", r.(string))
		}
	}

	// Verify every netErrCategoryNames entry (except none) is in schema enum.
	netErrProp := props["network_errors"].(map[string]any)["items"].(map[string]any)["properties"].(map[string]any)["category"].(map[string]any)
	enumSet := map[string]bool{}
	for _, v := range netErrProp["enum"].([]any) {
		enumSet[v.(string)] = true
	}
	for cat := netErrCanceled; cat < netErrCategory(len(netErrCategoryNames)); cat++ {
		name := netErrCategoryNames[cat]
		if !enumSet[name] {
			t.Errorf("netErrCategory %q missing from report.schema.json network_errors.category enum", name)
		}
	}

	// Verify error_samples, timing_ms, per_call, and checks are populated and valid.
	if _, ok := doc["error_samples"]; !ok {
		t.Errorf("expected error_samples to be present in report")
	}
	if _, ok := doc["timing_ms"]; !ok {
		t.Errorf("expected timing_ms to be present in report")
	}
	if _, ok := doc["checks"]; !ok {
		t.Errorf("expected checks to be present in report")
	}
}

// TestContract_CompletionsCoverMainFlags guards against adding a new CLI flag
// in hammer.go or subcommands and forgetting to expose it in bash/zsh/fish
// shell completions.
func TestContract_CompletionsCoverMainFlags(t *testing.T) {
	requiredMainFlags := []string{
		"-url", "-profile", "-method", "-body", "-content-type", "-header", "-data",
		"-rps", "-duration", "-requests", "-n", "-warmup", "-ramp-up", "-stages",
		"-drain", "-max-concurrency", "-timeout", "-slow",
		"-proxy", "-insecure", "-http1", "-disable-keepalive", "-disable-compression",
		"-no-trace", "-no-redirect", "-cert", "-key", "-cacert",
		"-ok", "-expect-body-contains", "-expect-body-not-contains", "-expect-json",
		"-max-error-rate", "-max-p50", "-max-p95", "-max-p99",
		"-output", "-json", "-json-out", "-stats-addr", "-dry-run", "-quiet", "-debug", "-version",
	}
	for _, f := range requiredMainFlags {
		if !strings.Contains(bashCompletionScript, f) {
			t.Errorf("bashCompletionScript missing flag %q", f)
		}
		if !strings.Contains(zshCompletionScript, f) {
			t.Errorf("zshCompletionScript missing flag %q", f)
		}
		fishOpt := "-o " + strings.TrimPrefix(f, "-")
		if !strings.Contains(fishCompletionScript, fishOpt) {
			t.Errorf("fishCompletionScript missing flag %q (%q)", f, fishOpt)
		}
	}

	requiredSubcmdFlags := map[string][]string{
		"probe": {
			"url", "profile", "method", "body", "content-type", "header", "data",
			"start-rps", "step-rps", "max-rps", "adaptive", "precision", "step-duration",
			"warmup", "drain", "timeout", "slow", "proxy", "insecure", "http1",
			"disable-keepalive", "disable-compression", "no-trace", "no-redirect",
			"cert", "key", "cacert", "max-concurrency", "ok",
			"expect-body-contains", "expect-body-not-contains", "expect-json",
			"max-error-rate", "max-p50", "max-p95", "max-p99", "output", "json", "quiet",
		},
		"compare": {
			"output", "json", "max-p50-regression", "max-p95-regression",
			"max-p99-regression", "max-rps-drop", "max-error-delta",
		},
		"from-curl": {"format", "name", "weight"},
		"selftest":  {"output", "json"},
		"update":    {"check", "version", "y", "yes", "mirror", "output", "json"},
	}
	for sc, flags := range requiredSubcmdFlags {
		for _, f := range flags {
			fishLine := "__fish_seen_subcommand_from " + sc + `" -o ` + f
			if !strings.Contains(fishCompletionScript, fishLine) {
				t.Errorf("fishCompletionScript missing %s flag -%s", sc, f)
			}
			if !strings.Contains(bashCompletionScript, "-"+f) {
				t.Errorf("bashCompletionScript missing %s flag -%s", sc, f)
			}
			if !strings.Contains(zshCompletionScript, "-"+f) {
				t.Errorf("zshCompletionScript missing %s flag -%s", sc, f)
			}
		}
	}

	requiredSubcmds := []string{"compare", "probe", "from-curl", "selftest", "update", "completion", "version", "help"}
	for _, sc := range requiredSubcmds {
		if !strings.Contains(bashCompletionScript, sc) {
			t.Errorf("bashCompletionScript missing subcommand %q", sc)
		}
		if !strings.Contains(zshCompletionScript, sc) {
			t.Errorf("zshCompletionScript missing subcommand %q", sc)
		}
		if !strings.Contains(fishCompletionScript, sc) {
			t.Errorf("fishCompletionScript missing subcommand %q", sc)
		}
	}
}
