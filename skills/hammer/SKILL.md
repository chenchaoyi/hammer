---
name: hammer
description: Run HTTP(S) load tests, weighted traffic profiles, and automated SLO checks using the `hammer` CLI with machine-readable JSON output and deterministic exit codes. Use when benchmarking endpoints, verifying latency/error-rate SLOs, smoke-testing services under load, or generating weighted multi-endpoint HTTP traffic.
---

# hammer — Agent Load Testing Skill

`hammer` is a single-binary, zero-dependency HTTP(S) load generator designed for autonomous execution without scraping human text.

## 1. Verify Installation

Check availability and binary health before relying on results:

```sh
hammer version
hammer selftest -output json
```

If `hammer` is not installed:

```sh
# macOS / Linux (Homebrew)
brew install chenchaoyi/tap/hammer

# Linux / macOS (release installer)
curl -fsSL https://github.com/chenchaoyi/hammer/releases/latest/download/install.sh | sh
```

## 2. Recommended Automation Recipe

Always combine `-output json` + `-quiet` so **stdout** is pure JSON and **stderr** carries only errors:

```sh
hammer -url https://api.example.com/health \
       -rps 50 -duration 15s \
       -output json -quiet \
       -max-error-rate 0.01 -max-p95 250ms -max-p99 500ms
```

### Stable Exit Codes

| Code | Meaning | Agent Action |
|---|---|---|
| `0` | Run completed; all configured SLO checks passed (or none set) | Proceed / report pass |
| `1` | Run completed; one or more SLO checks failed (or 0 samples for latency check) | Inspect `.checks.results`, `.status_codes`, `.network_errors` |
| `2` | Invalid flags or arguments | Fix CLI invocation |
| `3` | Setup or I/O error (profile parse, proxy, stats bind, output write) | Inspect stderr and fix inputs/environment |

## 3. Common Patterns

### Single endpoint with auth, headers, file body, and templates

Headers, URLs, and bodies support Go `text/template` functions (`uuid`, `randInt N`, `randIntRange LO HI`, `randString N`, `pickOne A B ...`, `now`, `nowNano`, `env "VAR"`, `seq`). Prefix `-body` with `@path` to read from a file:

```sh
hammer -url 'https://api.example.com/v1/items/{{ seq }}' \
       -method POST \
       -content-type REST \
       -header 'Authorization: Bearer {{ env "API_TOKEN" }}' \
       -header 'X-Request-Id: {{ uuid }}' \
       -body @payload.json \
       -warmup 3s -rps 30 -n 300 -drain 5s -output json -quiet
```

### Validate & preview requests before sending traffic (`-dry-run`)

```sh
cat profile.json | hammer -profile - -dry-run -output json
```

### Baseline vs current regression gate (`hammer compare`)

Diff two `-json-out` reports and exit `1` on latency, throughput, or error-rate regression:

```sh
hammer compare \
  -max-p95-regression 15% \
  -max-p99-regression 20% \
  -max-rps-drop 10% \
  -max-error-delta 0.01 \
  -output json \
  baseline.json current.json
```

### Target virtual host behind an IP / Ingress

Passing `-header 'Host: api.example.com'` sets Go's `req.Host` on the wire:

```sh
hammer -url https://10.0.0.12/health -header 'Host: api.example.com' -insecure -rps 20 -duration 10s -output json -quiet
```

### Weighted traffic mix via stdin (no temp file)

```sh
cat <<'EOF' | hammer -profile - -rps 100 -duration 30s -output json -quiet -max-error-rate 0.01
[
  {"Weight": 70, "Method": "GET",  "URL": "https://api.example.com/items/{{ randInt 1000 }}"},
  {"Weight": 20, "Method": "POST", "URL": "https://api.example.com/items", "Type": "REST", "Body": "{\"id\":\"{{ uuid }}\"}"},
  {"Weight": 10, "Method": "DELETE", "URL": "https://api.example.com/items/{{ randInt 1000 }}"}
]
EOF
```

### Safety controls for fragile targets

- `-warmup 5s`: warms caches/JIT/connections before recording metrics or evaluating SLOs.
- `-n 200` / `-requests 200`: stops after an exact number of measured requests.
- `-drain 5s`: gracefully waits for in-flight requests to finish after `-duration` ends.
- `-max-concurrency 64`: caps in-flight requests so a slow server cannot pile up goroutines.
- `-timeout 5s`: caps per-request latency.
- `-no-redirect`: inspects 3xx responses directly without following `Location`.
- `-ok "404,409"`: treats expected non-2xx/3xx codes as successes.

## 4. Interpreting the JSON Report

Key fields in stdout JSON:

- `sent`, `received`, `errors`, `canceled`, `error_rate`, `achieved_rps`
- `status_codes`: `[{"code": 200, "count": ...}]`
- `network_errors`: `[{"category": "timeout|conn|dns|tls|canceled|other", "count": ...}]`
- `error_samples`: up to 5 deduplicated representative error messages with counts
- `latency_ms`: `{samples, min, mean, p50, p90, p95, p99, max}`
- `per_call`: per-endpoint `name`, `method`, `url`, `count`, `errors`, `avg_rt_sec`, `p50_ms`, `p95_ms`, `p99_ms`
- `checks`: `{passed, results: [{name, limit, actual, unit, ok, reason?}]}` (present when any `-max-*` flag is set)

## 5. Rules of Thumb

- Start with low `-rps` and short `-duration` (e.g. `10` rps for `5s`) before scaling up against non-local environments.
- Never load-test third-party or production endpoints without explicit authorization.
- Check `hammer update -check -json` when verifying whether a newer release is available.
