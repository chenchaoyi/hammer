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
	})
}
