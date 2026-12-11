package main

import (
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/chenchaoyi/hammer/profile"
)

type parsedCurl struct {
	Call     *profile.Call
	Insecure bool
	Proxy    string
}

func runFromCurl(args []string) int {
	fs := flag.NewFlagSet("from-curl", flag.ContinueOnError)
	format := fs.String("format", "profile", "output format: profile (JSON array) or cmd (hammer CLI command)")
	name := fs.String("name", "", "optional Call Name label for the generated profile")
	weight := fs.Float64("weight", 1, "weight for the generated profile Call")

	fs.Usage = func() {
		fmt.Fprint(fs.Output(), `hammer from-curl — convert a curl command into a hammer profile or CLI command

Reads a curl command from stdin (e.g. copied from browser DevTools or Postman)
or from arguments after "--", and outputs a ready-to-use hammer profile JSON
array (default) or an equivalent hammer CLI command.

Usage:
  pbpaste | hammer from-curl
  hammer from-curl [-format profile|cmd] [-name label] -- curl -X POST https://...

Examples:
  echo "curl -X POST https://api.example.com/items -H 'Authorization: Bearer t' -d '{\"x\":1}'" | hammer from-curl
  echo "curl https://api.example.com/health" | hammer from-curl -format cmd
  pbpaste | hammer from-curl | hammer -profile - -rps 20 -duration 10s

Options:
`)
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return exitOK
		}
		return exitUsage
	}
	if math.IsNaN(*weight) || math.IsInf(*weight, 0) || *weight <= 0 {
		fmt.Fprintln(os.Stderr, "Error: -weight must be a finite positive number")
		return exitUsage
	}
	switch *format {
	case "profile", "cmd":
	default:
		fmt.Fprintf(os.Stderr, "Error: -format must be \"profile\" or \"cmd\", got %q\n", *format)
		return exitUsage
	}

	var tokens []string
	if fs.NArg() > 0 && !(fs.NArg() == 1 && fs.Arg(0) == "-") {
		if fs.NArg() == 1 && strings.ContainsAny(fs.Arg(0), " \t\n") {
			var err error
			tokens, err = splitShellWords(fs.Arg(0))
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error: parse curl command: %v\n", err)
				return exitUsage
			}
		} else {
			tokens = fs.Args()
		}
	} else {
		raw, err := io.ReadAll(os.Stdin)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: read stdin: %v\n", err)
			return exitSetup
		}
		tokens, err = splitShellWords(string(raw))
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: parse curl command: %v\n", err)
			return exitUsage
		}
	}

	parsed, err := parseCurlTokens(tokens)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return exitUsage
	}
	parsed.Call.Weight = float32(*weight)
	if *name != "" {
		parsed.Call.Name = *name
	}

	if *format == "cmd" {
		fmt.Fprintln(os.Stdout, formatHammerCommand(parsed))
		return exitOK
	}

	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode([]*profile.Call{parsed.Call}); err != nil {
		fmt.Fprintf(os.Stderr, "Error: encode profile: %v\n", err)
		return exitSetup
	}
	return exitOK
}

// splitShellWords splits a POSIX-style shell command string, handling single
// quotes, double quotes, bash ANSI-C quotes ($'...'), backslash escapes, and
// `\<newline>` continuations.
func splitShellWords(s string) ([]string, error) {
	// Normalize line continuations first.
	s = strings.ReplaceAll(s, "\\\r\n", " ")
	s = strings.ReplaceAll(s, "\\\n", " ")

	var words []string
	var cur strings.Builder
	inToken := false
	inSingle := false
	inDouble := false
	inDollarSingle := false

	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case inDollarSingle:
			if ch == '\'' {
				inDollarSingle = false
			} else if ch == '\\' && i+1 < len(s) {
				i++
				switch s[i] {
				case 'n':
					cur.WriteByte('\n')
				case 'r':
					cur.WriteByte('\r')
				case 't':
					cur.WriteByte('\t')
				case 'a':
					cur.WriteByte('\a')
				case 'b':
					cur.WriteByte('\b')
				case 'f':
					cur.WriteByte('\f')
				case 'v':
					cur.WriteByte('\v')
				case 'e', 'E':
					cur.WriteByte(0x1b)
				case '\'', '"', '\\':
					cur.WriteByte(s[i])
				case 'x':
					if i+2 < len(s) {
						if v, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
							cur.WriteByte(byte(v))
							i += 2
							continue
						}
					}
					cur.WriteString(`\x`)
				case 'u':
					if i+4 < len(s) {
						if v, err := strconv.ParseUint(s[i+1:i+5], 16, 32); err == nil {
							cur.WriteRune(rune(v))
							i += 4
							continue
						}
					}
					cur.WriteString(`\u`)
				default:
					cur.WriteByte('\\')
					cur.WriteByte(s[i])
				}
			} else {
				cur.WriteByte(ch)
			}
		case inSingle:
			if ch == '\'' {
				inSingle = false
			} else {
				cur.WriteByte(ch)
			}
		case inDouble:
			if ch == '"' {
				inDouble = false
			} else if ch == '\\' && i+1 < len(s) {
				next := s[i+1]
				if next == '"' || next == '\\' || next == '$' || next == '`' {
					cur.WriteByte(next)
					i++
				} else {
					cur.WriteByte(ch)
				}
			} else {
				cur.WriteByte(ch)
			}
		default:
			switch ch {
			case ' ', '\t', '\n', '\r':
				if inToken {
					words = append(words, cur.String())
					cur.Reset()
					inToken = false
				}
			case '$':
				if i+1 < len(s) && s[i+1] == '\'' {
					inDollarSingle = true
					inToken = true
					i++
				} else {
					cur.WriteByte(ch)
					inToken = true
				}
			case '\'':
				inSingle = true
				inToken = true
			case '"':
				inDouble = true
				inToken = true
			case '\\':
				if i+1 < len(s) {
					i++
					cur.WriteByte(s[i])
					inToken = true
				}
			default:
				cur.WriteByte(ch)
				inToken = true
			}
		}
	}
	if inSingle || inDouble || inDollarSingle {
		return nil, fmt.Errorf("unterminated quote in curl command")
	}
	if inToken {
		words = append(words, cur.String())
	}
	return words, nil
}

func parseCurlTokens(tokens []string) (*parsedCurl, error) {
	if len(tokens) == 0 {
		return nil, fmt.Errorf("empty curl command")
	}
	if tokens[0] == "curl" {
		tokens = tokens[1:]
	}
	if len(tokens) == 0 {
		return nil, fmt.Errorf("no URL found in curl command")
	}

	var (
		method     string
		targetURL  string
		bodyParts  []string
		headers    = map[string]string{}
		insecure   bool
		proxyURL   string
		hasBodyOpt bool
		hasJSONOpt bool
		forceGet   bool
	)

	nextVal := func(i *int, opt string) (string, error) {
		if *i+1 >= len(tokens) {
			return "", fmt.Errorf("curl option %s requires a value", opt)
		}
		*i++
		return tokens[*i], nil
	}

	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		// Support GNU-style "--option=value" form cleanly by splitting into
		// option + inline value before dispatching.
		inlineVal := ""
		hasInline := false
		if strings.HasPrefix(tok, "--") {
			if opt, val, ok := strings.Cut(tok, "="); ok {
				tok = opt
				inlineVal = val
				hasInline = true
			}
		}
		getVal := func(opt string) (string, error) {
			if hasInline {
				return inlineVal, nil
			}
			return nextVal(&i, opt)
		}

		switch {
		case tok == "-X" || tok == "--request":
			v, err := getVal(tok)
			if err != nil {
				return nil, err
			}
			method = strings.ToUpper(strings.TrimSpace(v))
		case strings.HasPrefix(tok, "-X") && len(tok) > 2:
			method = strings.ToUpper(strings.TrimSpace(tok[2:]))
		case tok == "-H" || tok == "--header":
			v, err := getVal(tok)
			if err != nil {
				return nil, err
			}
			if k, val, ok := strings.Cut(v, ":"); ok {
				k = strings.TrimSpace(k)
				if k != "" {
					headers[k] = strings.TrimSpace(val)
				}
			}
		case tok == "-d" || tok == "--data" || tok == "--data-raw" || tok == "--data-binary" || tok == "--data-ascii" || tok == "--data-urlencode":
			v, err := getVal(tok)
			if err != nil {
				return nil, err
			}
			bodyParts = append(bodyParts, v)
			hasBodyOpt = true
		case tok == "--json":
			v, err := getVal(tok)
			if err != nil {
				return nil, err
			}
			bodyParts = append(bodyParts, v)
			hasBodyOpt = true
			hasJSONOpt = true
		case tok == "--url":
			v, err := getVal(tok)
			if err != nil {
				return nil, err
			}
			targetURL = v
		case tok == "-u" || tok == "--user":
			v, err := getVal(tok)
			if err != nil {
				return nil, err
			}
			headers["Authorization"] = "Basic " + base64.StdEncoding.EncodeToString([]byte(v))
		case tok == "-A" || tok == "--user-agent":
			v, err := getVal(tok)
			if err != nil {
				return nil, err
			}
			headers["User-Agent"] = v
		case tok == "-b" || tok == "--cookie":
			v, err := getVal(tok)
			if err != nil {
				return nil, err
			}
			headers["Cookie"] = v
		case tok == "-e" || tok == "--referer":
			v, err := getVal(tok)
			if err != nil {
				return nil, err
			}
			headers["Referer"] = v
		case tok == "-x" || tok == "--proxy":
			v, err := getVal(tok)
			if err != nil {
				return nil, err
			}
			proxyURL = v
		case tok == "-k" || tok == "--insecure":
			insecure = true
		case tok == "-I" || tok == "--head":
			method = "HEAD"
		case tok == "-G" || tok == "--get":
			forceGet = true
			if method == "" {
				method = "GET"
			}
		case tok == "--compressed" || tok == "-s" || tok == "--silent" || tok == "-S" || tok == "--show-error" ||
			tok == "-L" || tok == "--location" || tok == "-i" || tok == "--include" || tok == "-v" || tok == "--verbose":
			// Common harmless curl flags; ignore cleanly.
		case strings.HasPrefix(tok, "-"):
			// Unknown curl option: skip flag (and skip following arg if it takes a value for known curl flags).
			if !hasInline && (tok == "-o" || tok == "--output" || tok == "-m" || tok == "--max-time" || tok == "--connect-timeout") {
				_, _ = nextVal(&i, tok)
			}
		default:
			if targetURL == "" {
				targetURL = tok
			}
		}
	}

	if targetURL == "" {
		return nil, fmt.Errorf("no URL found in curl command")
	}
	if method == "" {
		if hasBodyOpt {
			method = "POST"
		} else {
			method = "GET"
		}
	}

	if hasJSONOpt {
		hasHeader := func(name string) bool {
			for k := range headers {
				if strings.EqualFold(k, name) {
					return true
				}
			}
			return false
		}
		if !hasHeader("Content-Type") {
			headers["Content-Type"] = "application/json"
		}
		if !hasHeader("Accept") {
			headers["Accept"] = "application/json"
		}
	}

	body := strings.Join(bodyParts, "&")
	if forceGet && body != "" {
		sep := "?"
		if strings.Contains(targetURL, "?") {
			sep = "&"
		}
		targetURL = targetURL + sep + body
		body = ""
	}
	call := &profile.Call{
		Weight: 1,
		Method: method,
		URL:    targetURL,
		Body:   body,
	}
	if len(headers) > 0 {
		call.Headers = headers
	}
	return &parsedCurl{Call: call, Insecure: insecure, Proxy: proxyURL}, nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func formatHammerCommand(p *parsedCurl) string {
	parts := []string{"hammer", "-url", shellQuote(p.Call.URL)}
	if p.Call.Method != "" && p.Call.Method != "GET" {
		m := p.Call.Method
		if strings.ContainsAny(m, " \t\n'\"\\$`|&;<>()") {
			m = shellQuote(m)
		}
		parts = append(parts, "-method", m)
	}
	keys := make([]string, 0, len(p.Call.Headers))
	for k := range p.Call.Headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		parts = append(parts, "-header", shellQuote(k+": "+p.Call.Headers[k]))
	}
	if p.Call.Body != "" {
		parts = append(parts, "-body", shellQuote(p.Call.Body))
	}
	if p.Proxy != "" {
		parts = append(parts, "-proxy", shellQuote(p.Proxy))
	}
	if p.Insecure {
		parts = append(parts, "-insecure")
	}
	return strings.Join(parts, " ")
}
