package main

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/chenchaoyi/hammer/profile"
)

func FuzzFromCurl(f *testing.F) {
	seeds := []string{
		`curl https://api.example.com/health`,
		`curl -X POST 'https://api.example.com/items' -H 'Content-Type: application/json' -d '{"a":1}'`,
		`curl --request=PUT --url='https://api.example.com/v1/x?a=1&b=2' --header='X-Key: val' --data-raw='hello'`,
		"curl -k -u user:pass \\\n  -H \"Authorization: Bearer tok\" \\\n  https://example.com",
		`curl -X`,
		`curl 'unterminated`,
		``,
		`curl --url=http://example.com -d "a=1" -d "b=2" -G`,
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		toks, err := splitShellWords(raw)
		if err != nil {
			return
		}
		parsed, err := parseCurlTokens(toks)
		if err != nil {
			return
		}
		if parsed == nil || parsed.Call == nil {
			t.Fatalf("parseCurlTokens returned nil without error for %q", raw)
		}
		if parsed.Call.Method == "" || parsed.Call.URL == "" {
			t.Fatalf("parsed call missing Method or URL: %+v", parsed.Call)
		}
		// Any valid parsed call must serialize as JSON without error.
		b, err := json.Marshal([]*profile.Call{parsed.Call})
		if err != nil {
			t.Fatalf("marshal parsed call: %v", err)
		}
		_ = bytes.NewReader(b)
	})
}

func FuzzCheckExpectJSON(f *testing.F) {
	f.Add([]byte(`{"code":0,"data":{"status":"ok"},"items":[{"id":42}]}`), "items.0.id", "42")
	f.Add([]byte(`{"a":null,"b":true,"c":12345678901234567890}`), "c", "12345678901234567890")
	f.Add([]byte(`[1,2,3]`), "1", "2")
	f.Add([]byte(`not json`), "code", "0")
	f.Add([]byte(``), "", "")
	f.Fuzz(func(t *testing.T, body []byte, path, want string) {
		if path == "" {
			return
		}
		// Must never panic on arbitrary bytes or paths.
		_ = checkExpectJSONBytes(body, map[string]string{path: want})
	})
}

func FuzzParseStages(f *testing.F) {
	for _, s := range []string{
		"",
		"20:10s,50:20s,100:1m",
		"1:1ms",
		"bad",
		"0:10s",
		"10:0s",
		"10:2000000h,10:2000000h",
		"999999999999:1s",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		stages, err := parseStages(raw)
		if err != nil || len(stages) == 0 {
			return
		}
		sched := rateSchedule{stages: stages}
		total := sched.totalStageDuration()
		if total <= 0 {
			t.Fatalf("parsed non-empty stages with non-positive total duration %v for %q", total, raw)
		}
		for _, st := range stages {
			if st.RPS <= 0 || st.Duration <= 0 {
				t.Fatalf("invalid parsed stage %+v from %q", st, raw)
			}
		}
		if _, done := sched.rpsAt(total); !done {
			t.Fatalf("expected done=true at total duration %v", total)
		}
	})
}
