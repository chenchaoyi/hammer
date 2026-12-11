# Practical Workflows

Task-oriented recipes for load shaping, capacity discovery, CI regression gates, live observability, and local testing.

## Dry-Run Preview

Validate profile syntax, weights, `-body @file`, CSV `-data`, and template expansion without sending any HTTP requests:

```shell
hammer -profile mix.json -data users.csv -dry-run
hammer -profile mix.json -dry-run -output json
```

## Warmup, Exact Requests & Graceful Drain

Avoid cold-start skew (JIT, TLS pools, caches) with `-warmup`, stop after an exact sample size with `-n` / `-requests`, and let in-flight requests finish cleanly with `-drain`:

```shell
# Warm up for 5s (not recorded), then run 1,000 measured requests at 100 RPS
hammer -url https://api.example.com/items -warmup 5s -n 1000 -rps 100

# Fixed duration with graceful 5s drain so slow in-flight requests aren't canceled
hammer -url https://api.example.com/slow -rps 50 -duration 30s -drain 5s
```

## Ramp-Up & Staged Load

Test autoscaling (HPA), connection pools, or step-wise load behavior:

```shell
# Linearly ramp from 10 RPS to 100 RPS over 20s, then hold for 40s (total 1m)
hammer -url https://api.example.com/health -rps 100 -ramp-up 20s -duration 1m

# Multi-stage schedule: 20 RPS (10s) -> 50 RPS (20s) -> 100 RPS (20s)
hammer -url https://api.example.com/health -stages "20:10s,50:20s,100:20s"
```

## Capacity Discovery (`hammer probe`)

Automatically find the highest RPS your target can sustain without breaking your SLOs.

**Adaptive mode (`-adaptive`, recommended for wide ranges)** exponentially doubles RPS until the first failure (`20 -> 40 -> 80 -> 160 -> 320 FAIL`), then binary-searches the interval down to `-precision` (defaults to `-step-rps`):

```shell
hammer probe -adaptive -url https://api.example.com/health \
             -start-rps 20 -max-rps 2000 -precision 20 -step-duration 10s \
             -max-p99 250ms -max-error-rate 0.01
```

**Linear mode (default)** steps upward by fixed `-step-rps`:

```shell
hammer probe -url https://api.example.com/health \
             -start-rps 20 -step-rps 20 -max-rps 200 -step-duration 10s \
             -max-p99 250ms -max-error-rate 0.01
```

For AI agents and automation, add `-output json -quiet`:

```shell
hammer probe -adaptive -url https://api.example.com/health \
             -start-rps 20 -max-rps 2000 -precision 20 -step-duration 10s \
             -max-p99 250ms -output json -quiet
```

- If no `-max-*` SLO flag is given, `probe` defaults to `-max-error-rate 0.01` (<= 1% errors).
- Exits `0` if `max_safe_rps > 0`, `1` if even `-start-rps` violated SLOs.

## Baseline Regression Gate (`hammer compare`)

Save JSON reports before and after a release, then diff both global and per-endpoint metrics with automated regression thresholds:

```shell
# Capture baseline & candidate
hammer -url https://staging/api -rps 100 -duration 30s -quiet -json-out baseline.json
# ... deploy change ...
hammer -url https://staging/api -rps 100 -duration 30s -quiet -json-out current.json

# Compare and fail (exit 1) on regression
hammer compare \
  -max-p50-regression 15% \
  -max-p95-regression 15% \
  -max-p99-regression 20% \
  -max-rps-drop 10% \
  -max-error-delta 0.01 \
  baseline.json current.json

# Emit GitHub-Flavored Markdown directly to a GitHub Actions Job Summary
hammer compare -max-p99-regression 15% -output markdown baseline.json current.json >> "$GITHUB_STEP_SUMMARY"
```

Pass `-output json` (or `-json`) for machine-readable diff output (includes `per_call` endpoint deltas).

## Import from cURL (`hammer from-curl`)

Convert a `curl` command copied from browser DevTools or Postman into a `hammer` JSON profile or CLI command:

```shell
# From clipboard to a profile file
pbpaste | hammer from-curl -name checkout > checkout.json

# Or pipe straight into hammer
pbpaste | hammer from-curl | hammer -profile - -rps 20 -duration 10s

# Or print an equivalent one-line hammer CLI command
pbpaste | hammer from-curl -format cmd
```

## Live Monitoring & Prometheus

Enable the opt-in HTTP stats server with `-stats-addr`:

```shell
hammer -url https://api.example.com/health -rps 100 -duration 5m -stats-addr :9001 &

curl http://localhost:9001/stats                # human-readable live counters
curl 'http://localhost:9001/stats?format=json'  # JSON snapshot (same shape as final report)
curl http://localhost:9001/metrics              # Prometheus exposition format
```

Exposed Prometheus metrics:
- `hammer_requests_sent_total`, `hammer_requests_received_total`, `hammer_requests_errors_total`, `hammer_requests_canceled_total`
- `hammer_bytes_received_total`, `hammer_bytes_sent_total`
- `hammer_status_code_total{code="..."}`
- `hammer_latency_ms{quantile="0.5|0.9|0.95|0.99"}`, `hammer_latency_ms_sum`, and `hammer_latency_ms_count`

## Local Benchmark & Chaos Server (`cmd/testserver`)

Develop or rehearse workflows offline using the bundled test server:

```shell
go run ./cmd/testserver -addr :9000
```

Endpoints:
- `/hello` — HTML response
- `/hello_in_json` — JSON response
- `/bench?delay=20ms&jitter=10ms&status=200&error_rate=0.05&size=512` — configurable latency, jitter, status code, random 500 error injection, and response payload size

Example:
```shell
hammer probe -url 'http://127.0.0.1:9000/bench?delay=15ms&jitter=10ms' \
             -start-rps 20 -step-rps 20 -max-rps 100 -step-duration 3s -max-p99 40ms
```

## Shell Completion

Homebrew installations (`brew install chenchaoyi/tap/hammer`) automatically install `bash`, `zsh`, and `fish` completions. For manual / script installs:

```shell
# bash
source <(hammer completion bash)

# zsh (add to ~/.zshrc)
eval "$(hammer completion zsh)"

# fish
hammer completion fish | source
```
