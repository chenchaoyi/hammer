# JSON Output Schemas

Every machine-readable mode in `hammer` writes strictly valid JSON to **stdout** and keeps all progress/diagnostic logs on **stderr**.

Machine-readable JSON Schema (Draft 2020-12) files live in `schemas/`:
- [schemas/profile.schema.json](../schemas/profile.schema.json)
- [schemas/report.schema.json](../schemas/report.schema.json)

## 1. Load Test Report (`hammer -output json` / `-json-out`)

Also served live at `GET /stats?format=json` (or with `Accept: application/json`).

```json
{
  "start_time": "2026-12-06T10:00:00Z",
  "end_time": "2026-12-06T10:00:30Z",
  "duration_sec": 30.01,
  "target_rps": 100,
  "achieved_rps": 99.8,
  "profile": "profiles/httpbin.json",
  "sent": 3000,
  "received": 2995,
  "errors": 5,
  "canceled": 0,
  "slow": 2,
  "error_rate": 0.001667,
  "slow_threshold_sec": 1,
  "bytes_sent": 42000,
  "bytes_received": 1536000,
  "throughput_mb_per_sec": 0.0488,
  "status_codes": [
    { "code": 200, "count": 2995 },
    { "code": 500, "count": 5 }
  ],
  "network_errors": [
    { "category": "timeout", "count": 0 }
  ],
  "error_samples": [
    { "category": "assertion", "message": "response body missing \"ok\"", "count": 3 }
  ],
  "latency_ms": {
    "samples": 2995,
    "min": 12.4,
    "mean": 45.2,
    "p50": 41.0,
    "p90": 72.5,
    "p95": 88.1,
    "p99": 140.3,
    "max": 290.8
  },
  "timing_ms": {
    "dns_avg_ms": 0.4,
    "conn_avg_ms": 1.2,
    "tls_avg_ms": 4.8,
    "ttfb_avg_ms": 38.5,
    "transfer_avg_ms": 0.6,
    "reused_conns": 2980
  },
  "per_call": [
    {
      "name": "get-user",
      "method": "GET",
      "url": "https://api.example.com/users/1",
      "count": 2000,
      "errors": 2,
      "avg_rt_sec": 0.042,
      "p50_ms": 39.1,
      "p95_ms": 81.4,
      "p99_ms": 125.0
    }
  ],
  "checks": {
    "passed": true,
    "results": [
      { "name": "error_rate", "limit": 0.01, "actual": 0.001667, "unit": "", "ok": true },
      { "name": "p99_ms", "limit": 500, "actual": 140.3, "unit": "ms", "ok": true }
    ]
  }
}
```

- `checks` is omitted when no `-max-*` flag is configured.
- `error_samples` is omitted when empty (capped at 5 deduplicated entries).
- `CheckResult.reason` is populated when a check fails for structural reasons (e.g. `"no successful samples"`).

## 2. Capacity Probe (`hammer probe -output json`)

```json
{
  "mode": "adaptive",
  "target": "https://api.example.com/health",
  "start_rps": 20,
  "step_rps": 20,
  "max_rps": 200,
  "step_duration_sec": 10,
  "max_safe_rps": 80,
  "breaking_rps": 100,
  "steps": [
    {
      "target_rps": 80,
      "achieved_rps": 79.9,
      "sent": 800,
      "received": 800,
      "errors": 0,
      "error_rate": 0,
      "p50_ms": 18.2,
      "p95_ms": 64.5,
      "p99_ms": 112.0,
      "passed": true,
      "checks": { "passed": true, "results": [] }
    }
  ]
}
```

## 3. Baseline Comparison (`hammer compare -output json`)

```json
{
  "baseline": "baseline.json",
  "current": "current.json",
  "metrics": [
    { "name": "achieved_rps", "unit": "rps", "baseline": 100, "current": 98, "delta": -2, "delta_pct": -2, "has_pct_base": true },
    { "name": "p99_ms", "unit": "ms", "baseline": 100, "current": 108, "delta": 8, "delta_pct": 8, "has_pct_base": true }
  ],
  "per_call": [
    {
      "key": "get-user",
      "name": "get-user",
      "method": "GET",
      "url": "https://api.example.com/users/1",
      "base_count": 1000,
      "curr_count": 990,
      "base_errors": 0,
      "curr_errors": 2,
      "base_p95_ms": 24.0,
      "curr_p95_ms": 28.8,
      "p95_delta_pct": 20.0,
      "has_p95_pct": true,
      "base_p99_ms": 40.0,
      "curr_p99_ms": 45.0,
      "p99_delta_pct": 12.5,
      "has_p99_pct": true
    }
  ],
  "checks": {
    "passed": true,
    "results": [
      { "name": "p99_regression", "limit": 15, "actual": 8, "unit": "%", "ok": true }
    ]
  }
}
```

## 4. Dry-Run Preview (`hammer -dry-run -output json`)

```json
{
  "dry_run": true,
  "profile": "profiles/httpbin.json",
  "calls": 2,
  "samples": [
    {
      "weight": 40,
      "weight_pct": 66.6667,
      "method": "GET",
      "url": "https://httpbin.org/get",
      "headers": [{ "Key": "User-Agent", "Value": "hammer/v1.9.0" }]
    }
  ]
}
```

## 5. Self-Test (`hammer selftest -output json`) & Update Check (`hammer update -check -json`)

```json
{ "passed": true, "total": 11, "failed": 0, "results": [{ "name": "...", "ok": true, "detail": "..." }] }
```

```json
{ "current": "v1.9.0", "latest": "v1.9.0", "update_available": false }
```

> Note: In `hammer probe` JSON output, `breaking_rps` is omitted (`omitempty`) when all steps up to `-max-rps` pass without breaking.
