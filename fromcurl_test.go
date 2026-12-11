package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chenchaoyi/hammer/profile"
)

func TestSplitShellWords(t *testing.T) {
	in := "curl -X POST \\\n  'https://api.example.com/v1/items' \\\n  -H \"Authorization: Bearer tok\" \\\n  --data-raw '{\"k\":\"v\"}'"
	words, err := splitShellWords(in)
	if err != nil {
		t.Fatalf("splitShellWords: %v", err)
	}
	want := []string{"curl", "-X", "POST", "https://api.example.com/v1/items", "-H", "Authorization: Bearer tok", "--data-raw", `{"k":"v"}`}
	if strings.Join(words, "|") != strings.Join(want, "|") {
		t.Errorf("words = %#v\nwant  = %#v", words, want)
	}
	if _, err := splitShellWords("curl 'unterminated"); err == nil {
		t.Error("expected error on unterminated quote")
	}
}

func TestParseCurlTokens(t *testing.T) {
	toks, err := splitShellWords(`curl 'https://api.example.com/orders' -H 'Content-Type: application/json' -u alice:secret -A 'my-app/1' -b 'sid=1' -k --compressed --data-raw '{"id":1}'`)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := parseCurlTokens(toks)
	if err != nil {
		t.Fatalf("parseCurlTokens: %v", err)
	}
	if parsed.Call.Method != "POST" {
		t.Errorf("Method = %q; want POST (inferred from --data-raw)", parsed.Call.Method)
	}
	if parsed.Call.URL != "https://api.example.com/orders" {
		t.Errorf("URL = %q", parsed.Call.URL)
	}
	if parsed.Call.Body != `{"id":1}` {
		t.Errorf("Body = %q", parsed.Call.Body)
	}
	if !parsed.Insecure {
		t.Error("Insecure = false; want true for -k")
	}
	if !strings.HasPrefix(parsed.Call.Headers["Authorization"], "Basic ") {
		t.Errorf("Authorization = %q; want Basic ...", parsed.Call.Headers["Authorization"])
	}
	if parsed.Call.Headers["User-Agent"] != "my-app/1" || parsed.Call.Headers["Cookie"] != "sid=1" {
		t.Errorf("unexpected headers: %+v", parsed.Call.Headers)
	}
}

func TestRunFromCurl_profileAndCmdAndStdin(t *testing.T) {
	t.Run("profile output is loadable by profile.LoadFromReader", func(t *testing.T) {
		var code int
		out := captureStdout(t, func() {
			code = runFromCurl([]string{
				"-name", "create-item",
				"-weight", "3",
				"--",
				"curl", "-X", "POST", "https://api.example.com/items",
				"-H", "Content-Type: application/json",
				"-d", `{"ok":true}`,
			})
		})
		if code != exitOK {
			t.Fatalf("exit=%d; want 0", code)
		}
		prof, err := profile.LoadFromReader(strings.NewReader(out))
		if err != nil {
			t.Fatalf("generated profile failed to load: %v\n%s", err, out)
		}
		if len(prof.Calls()) != 1 || prof.Calls()[0].Name != "create-item" || prof.Calls()[0].Weight != 3 {
			t.Errorf("unexpected loaded profile: %+v", prof.Calls())
		}
	})

	t.Run("cmd output from stdin", func(t *testing.T) {
		stdinPath := filepath.Join(t.TempDir(), "curl.txt")
		if err := os.WriteFile(stdinPath, []byte("curl -k -X DELETE https://api.example.com/items/1 -H 'X-Test: 1'\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(stdinPath)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		orig := os.Stdin
		os.Stdin = f
		t.Cleanup(func() { os.Stdin = orig })

		var code int
		out := captureStdout(t, func() { code = runFromCurl([]string{"-format", "cmd"}) })
		if code != exitOK {
			t.Fatalf("exit=%d; want 0", code)
		}
		for _, want := range []string{"hammer -url 'https://api.example.com/items/1'", "-method DELETE", "-header 'X-Test: 1'", "-insecure"} {
			if !strings.Contains(out, want) {
				t.Errorf("cmd output missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("help and usage errors", func(t *testing.T) {
		if code := runFromCurl([]string{"-h"}); code != exitOK {
			t.Errorf("-h exit=%d; want 0", code)
		}
		if code := runFromCurl([]string{"-format", "yaml", "--", "curl", "https://x"}); code != exitUsage {
			t.Errorf("bad format exit=%d; want 2", code)
		}
		if code := runFromCurl([]string{"-weight", "0", "--", "curl", "https://x"}); code != exitUsage {
			t.Errorf("zero weight exit=%d; want 2", code)
		}
		if code := runFromCurl([]string{"-weight", "NaN", "--", "curl", "https://x"}); code != exitUsage {
			t.Errorf("NaN weight exit=%d; want 2", code)
		}
		if code := runFromCurl([]string{"-weight", "+Inf", "--", "curl", "https://x"}); code != exitUsage {
			t.Errorf("+Inf weight exit=%d; want 2", code)
		}
	})
}

func TestFromCurl_DollarSingleQuote_GetQuery_AndProxy(t *testing.T) {
	t.Run("ANSI-C $'...' quoting from Chrome DevTools", func(t *testing.T) {
		in := `curl 'https://api.example.com/v1/items' -H 'Content-Type: application/json' --data-raw $'{"msg":"line1\nline2","q":"it\'s \x41\u0042"}'`
		toks, err := splitShellWords(in)
		if err != nil {
			t.Fatalf("splitShellWords: %v", err)
		}
		parsed, err := parseCurlTokens(toks)
		if err != nil {
			t.Fatalf("parseCurlTokens: %v", err)
		}
		wantBody := "{\"msg\":\"line1\nline2\",\"q\":\"it's AB\"}"
		if parsed.Call.Body != wantBody {
			t.Errorf("Body = %q; want %q", parsed.Call.Body, wantBody)
		}
		if parsed.Call.Method != "POST" {
			t.Errorf("Method = %q; want POST", parsed.Call.Method)
		}
	})

	t.Run("-G/--get appends -d data to URL query string", func(t *testing.T) {
		toks, err := splitShellWords(`curl -G https://api.example.com/search -d 'q=hammer' -d 'limit=10'`)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := parseCurlTokens(toks)
		if err != nil {
			t.Fatal(err)
		}
		if parsed.Call.Method != "GET" {
			t.Errorf("Method = %q; want GET", parsed.Call.Method)
		}
		if parsed.Call.URL != "https://api.example.com/search?q=hammer&limit=10" {
			t.Errorf("URL = %q", parsed.Call.URL)
		}
		if parsed.Call.Body != "" {
			t.Errorf("Body = %q; want empty for -G", parsed.Call.Body)
		}

		// When URL already has query params, join with &.
		toks2, err := splitShellWords(`curl --get 'https://api.example.com/search?v=2' -d 'q=go'`)
		if err != nil {
			t.Fatal(err)
		}
		parsed2, err := parseCurlTokens(toks2)
		if err != nil {
			t.Fatal(err)
		}
		if parsed2.Call.URL != "https://api.example.com/search?v=2&q=go" || parsed2.Call.Body != "" {
			t.Errorf("got URL=%q Body=%q", parsed2.Call.URL, parsed2.Call.Body)
		}
	})

	t.Run("-x/--proxy propagates to formatHammerCommand", func(t *testing.T) {
		toks, err := splitShellWords(`curl -x http://127.0.0.1:8888 https://api.example.com/health`)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := parseCurlTokens(toks)
		if err != nil {
			t.Fatal(err)
		}
		if parsed.Proxy != "http://127.0.0.1:8888" {
			t.Fatalf("Proxy = %q", parsed.Proxy)
		}
		cmd := formatHammerCommand(parsed)
		if !strings.Contains(cmd, "-proxy 'http://127.0.0.1:8888'") {
			t.Errorf("cmd missing -proxy: %s", cmd)
		}
	})

	t.Run("--json sets POST, body, Content-Type, Accept without clobbering explicit headers", func(t *testing.T) {
		toks, err := splitShellWords(`curl --json '{"id":42}' https://api.example.com/items`)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := parseCurlTokens(toks)
		if err != nil {
			t.Fatal(err)
		}
		if parsed.Call.Method != "POST" || parsed.Call.URL != "https://api.example.com/items" || parsed.Call.Body != `{"id":42}` {
			t.Fatalf("unexpected parsed --json call: %+v", parsed.Call)
		}
		if parsed.Call.Headers["Content-Type"] != "application/json" || parsed.Call.Headers["Accept"] != "application/json" {
			t.Fatalf("unexpected --json default headers: %+v", parsed.Call.Headers)
		}

		// Explicit -H Accept and inline --json= form should preserve explicit header.
		toks2, err := splitShellWords(`curl -H 'Accept: text/plain' --json='{"ok":true}' https://api.example.com/items`)
		if err != nil {
			t.Fatal(err)
		}
		parsed2, err := parseCurlTokens(toks2)
		if err != nil {
			t.Fatal(err)
		}
		if parsed2.Call.Headers["Accept"] != "text/plain" || parsed2.Call.Headers["Content-Type"] != "application/json" {
			t.Fatalf("explicit Accept was overwritten: %+v", parsed2.Call.Headers)
		}
	})
}
