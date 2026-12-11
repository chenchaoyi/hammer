---
name: hammer
description: Run HTTP(S) load tests, staged/ramped traffic, automated capacity discovery (`hammer probe`), baseline regression checks (`hammer compare`), and business-level response assertions using the `hammer` CLI with clean JSON stdout and deterministic exit codes. Use when benchmarking endpoints, validating latency/error SLOs, finding max safe RPS, or comparing performance before and after a change.
---

# hammer — Agent Load Testing Skill

`hammer` is a single-binary, zero-dependency HTTP(S) load generator designed for autonomous execution without temp files or scraping human text.

## 1. Verify Binary Health

```sh
hammer version
hammer selftest -output json
```

Install if missing:
- Homebrew (macOS & Linux): `brew install chenchaoyi/tap/hammer`
- Release installer: `curl -fsSL https://github.com/chenchaoyi/hammer/releases/latest/download/install.sh | sh`

## 2. Core Decision Table (Pick the Right Command)

| Agent Goal | Recommended Command |
|---|---|
| Single SLO load test | `hammer -url URL -rps 50 -duration 15s -output json -quiet -max-error-rate 0.01 -max-p99 500ms` |
| Warm up + exact request count | `hammer -url URL -warmup 3s -n 500 -rps 100 -drain 5s -output json -quiet` |
| Validate templates/profile before hitting target | `hammer -profile - -dry-run -output json` |
| Find max safe RPS within SLOs (adaptive binary search) | `hammer probe -adaptive -url URL -start-rps 20 -max-rps 2000 -precision 20 -step-duration 10s -max-p99 250ms -output json -quiet` |
| Compare baseline vs current (JSON or GitHub Markdown) | `hammer compare -max-p99-regression 15% -max-rps-drop 10% -max-error-delta 0.01 -output json base.json curr.json` |
| Convert a `curl` command into a hammer profile | `echo 'curl ...' \| hammer from-curl` (`-format cmd` for CLI) |
| Staged / ramped traffic | `hammer -url URL -stages "20:10s,50:20s,100:20s" -output json -quiet` |

## 3. Stable Exit Codes

| Code | Meaning | Agent Action |
|---|---|---|
| `0` | Passed (SLO/regression checks passed, or `probe` found `max_safe_rps > 0`) | Proceed / report pass |
| `1` | Failed (SLO violated, regression detected, `selftest` failed, or `probe` failed at `start-rps`) | Inspect `.checks.results`, `.status_codes`, `.network_errors`, `.error_samples`, `.timing_ms` |
| `2` | Invalid flags or arguments | Fix CLI invocation |
| `3` | Setup / I/O error (profile/CSV/TLS load, listener bind, file read/write) | Inspect stderr and fix inputs |

## 4. High-Value Patterns

### Catch "HTTP 200" business errors + send file body + correlated CSV rows

```sh
hammer -url 'https://api.example.com/v1/users/{{ data "user_id" }}' \
       -method POST -content-type REST -body @payload.json \
       -header 'Authorization: Bearer {{ data "token" }}' \
       -header 'X-Request-Id: {{ uuid }}' \
       -data users.csv \
       -expect-json 'code=0' \
       -expect-json 'data.status=ok' \
       -expect-body-not-contains '"error"' \
       -rps 30 -n 300 -output json -quiet
```

Template helpers: `uuid`, `randInt N`, `randIntRange LO HI`, `randString N`, `pickOne A B ...`, `now`, `nowNano`, `env "VAR"`, `seq`, `pickFile "file"`, `nextFile "file"`, `data "col"`.

### Target virtual host / mTLS / HTTP/1.1 / no redirects

```sh
hammer -url https://10.0.0.12/health -header 'Host: api.example.com' \
       -cert client.pem -key client.key -cacert ca.pem \
       -http1 -no-redirect -max-concurrency 64 -rps 20 -duration 10s -output json -quiet
```

### Weighted profile via stdin (no temp file)

```sh
cat <<'EOF' | hammer -profile - -rps 100 -duration 30s -output json -quiet -max-error-rate 0.01
[
  {"Name": "list", "Weight": 70, "Method": "GET", "URL": "https://api.example.com/items/{{ randInt 1000 }}", "ExpectStatus": [200]},
  {"Name": "create", "Weight": 30, "Method": "POST", "URL": "https://api.example.com/items", "Type": "REST", "Body": "{\"id\":\"{{ seq }}\"}", "ExpectContains": "\"ok\":true"}
]
EOF
```

## 5. Diagnosing Results from JSON Output

- **Overall health**: `sent`, `received`, `errors`, `canceled`, `error_rate`, `achieved_rps`, `bytes_received`, `throughput_mb_per_sec`
- **Root-cause breakdown**:
  - `timing_ms`: `{dns_avg_ms, conn_avg_ms, tls_avg_ms, ttfb_avg_ms, transfer_avg_ms, reused_conns}` — distinguish connection/TLS overhead vs server TTFB vs transfer size.
  - `status_codes` + `network_errors` (includes `"assertion"` for body mismatches) + `error_samples` (top 5 deduplicated error messages).
  - `per_call`: per-endpoint `name`, `count`, `errors`, `p50_ms`/`p95_ms`/`p99_ms` — pinpoint which endpoint degraded.
  - `checks`: `{passed, results: [{name, limit, actual, unit, ok, reason?}]}`.
- Every JSON-producing command (`hammer`, `probe`, `compare`, `selftest`, `update -check`) accepts `-json` as a shorthand alias for `-output json`.
- Full JSON schemas: see `docs/json-schema.md`.

## 6. Guardrails

- Start small (e.g. `-rps 10 -duration 5s` or `-dry-run`) before scaling up against shared or non-local services.
- Never load-test third-party or production endpoints without explicit user authorization.
- Use `-max-concurrency` and bounded `-timeout` when probing fragile targets.
- For extreme client RPS (>5k RPS) when phase breakdown isn't needed, pass `-no-trace -disable-compression` to minimize client CPU and GC allocations.
