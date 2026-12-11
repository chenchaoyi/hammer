# CLI Flags Reference

Run `hammer -h` for the grouped live reference, or `hammer help <subcommand>` / `hammer <subcommand> -h` for subcommand options (`probe`, `compare`, `from-curl`, `selftest`, `update`, `completion`).

## Target & Payload

Choose **one** of `-url` or `-profile`:

| Flag | Default | Description |
|---|---|---|
| `-url` | `""` | Single target URL (zero-config mode). Supports `{{ }}` templating. |
| `-profile` | `""` | Path to a profile JSON file, or `-` to read from stdin. |
| `-method` | `GET` | HTTP method for `-url` mode (`GET`, `POST`, `PUT`, `PATCH`, `DELETE`, …). |
| `-body` | `""` | Request body for `-url` mode. Prefix `@path` to read from a file (`@@` escapes a literal `@`). Supports templating. |
| `-content-type` | `""` | Content-Type for `-url` mode: `REST`, `WWW`, or any raw MIME value (case preserved). Applied on `POST`/`PUT`/`PATCH` or whenever a body is present. |
| `-header` | _(none)_ | HTTP header as `'Key: Value'`. Repeatable, supports multiple values for the same name, `Host` override, and templating. In `-profile` mode, applied as default headers to every call (per-call headers win). |
| `-data` | `""` | CSV file with a header row; exposes columns to `{{ data "col" }}` per request. |

## Load & Shaping

| Flag | Default | Description |
|---|---|---|
| `-rps` | `100` | Target requests per second (uses a high-precision deadline pacer). |
| `-duration` | `0` | Measurement duration (e.g. `30s`, `5m`). `0` runs until `-requests`, `-stages` ends, or `Ctrl+C`. |
| `-requests`, `-n` | `0` | Stop after dispatching `N` measured requests (`0` = unlimited). Dispatched requests drain naturally unless interrupted. |
| `-warmup` | `0` | Send unrecorded warmup traffic for this duration before measuring metrics and evaluating SLOs. |
| `-ramp-up` | `0` | Linearly ramp RPS from `max(1, rps/10)` up to `-rps` over this duration. Mutually exclusive with `-stages`. |
| `-stages` | `""` | Multi-stage schedule as comma-separated `<rps>:<duration>` pairs, e.g. `"20:10s,50:20s,100:20s"`. |
| `-drain` | `0` | Graceful drain timeout to let in-flight requests finish after `-duration` ends before canceling them. |
| `-max-concurrency` | `0` | Cap simultaneous in-flight requests (`0` = unlimited). Protects slow servers and client FD limits. |
| `-timeout` | `30s` | Per-request HTTP timeout. |

## Protocol & Security

| Flag | Default | Description |
|---|---|---|
| `-proxy` | `""` | HTTP proxy URL, e.g. `http://127.0.0.1:8888`. |
| `-insecure` | `false` | Skip TLS server certificate verification. |
| `-http1` | `false` | Force HTTP/1.1 by disabling HTTP/2 negotiation (useful for H1 vs H2 benchmarks). |
| `-disable-keepalive` | `false` | Disable HTTP keep-alive connection reuse (tests connection/TLS setup overhead). |
| `-disable-compression` | `false` | Disable automatic `Accept-Encoding: gzip` injection and response decompression (saves client CPU & memory at high RPS). |
| `-no-trace` | `false` | Disable per-request `httptrace` phase timings (`timing_ms`) for maximum client throughput and minimum allocations. |
| `-no-redirect` | `false` | Do not follow HTTP 3xx `Location` redirects; record 3xx responses directly. |
| `-cert` | `""` | Client TLS certificate PEM path for mTLS (requires `-key`). |
| `-key` | `""` | Client TLS private key PEM path for mTLS (requires `-cert`). |
| `-cacert` | `""` | Custom CA certificate PEM bundle added to system trust roots. |

## Assertions & SLOs

Any configured `-max-*` flag turns the run into a pass/fail gate (exit `1` on breach):

| Flag | Default | Description |
|---|---|---|
| `-ok` | `""` | Comma-separated extra status codes treated as success (e.g. `"404,409"`). 2xx and 3xx are always OK unless overridden by per-call `ExpectStatus`. |
| `-expect-body-contains` | `""` | Fail request (category `assertion`) if response body lacks this substring. |
| `-expect-body-not-contains` | `""` | Fail request (category `assertion`) if response body contains this substring. |
| `-expect-json` | _(none)_ | Repeatable `path=value` JSON assertion (e.g. `-expect-json 'code=0'`, `-expect-json 'data.items.0.id=42'`). Ignores JSON formatting/whitespace. |
| `-max-error-rate` | `-1` | Fail (exit `1`) if `errors / (errors + received)` exceeds fraction `[0,1]`; `-1` disables, `0` allows zero errors. |
| `-max-p50` | `0` | Fail (exit `1`) if p50 latency exceeds this duration (`0` disables). |
| `-max-p95` | `0` | Fail (exit `1`) if p95 latency exceeds this duration (`0` disables). |
| `-max-p99` | `0` | Fail (exit `1`) if p99 latency exceeds this duration (`0` disables). |

> **Zero-sample protection**: If any latency SLO (`-max-p50/p95/p99`) is set and zero requests succeeded, the check **fails** (`reason: "no successful samples"`) rather than falsely passing with `0ms`.

## Output & Diagnostics

| Flag | Default | Description |
|---|---|---|
| `-output` | `text` | Final report format on stdout: `text` or `json` (all logs stay on stderr). |
| `-json` | `false` | Shorthand alias for `-output json` (also supported on `probe`, `compare`, `selftest`, and `update -check`). |
| `-json-out` | `""` | Also write the structured JSON report to this file path (can be combined with `-output text`). |
| `-dry-run` | `false` | Validate profile/templates and print rendered request previews without sending traffic. |
| `-stats-addr` | `""` | Listen address for live `/stats` (text or `?format=json`) and `/metrics` (Prometheus). Empty disables. |
| `-slow` | `1s` | Threshold above which responses are counted as slow and logged (unless `-quiet`). |
| `-quiet` | `false` | Suppress the per-second monitor and informational logs on stderr. |
| `-debug` | `false` | Verbose per-request/response logging. |
| `-version` | `false` | Print version and exit (`hammer version` also supported). |

## Behavior Notes

- **Default `User-Agent`**: Requests send `User-Agent: hammer/<version>` unless overridden via `-header` or profile `Headers`.
- **Error categories**: `timeout`, `canceled` (in-flight at shutdown; excluded from `errors`), `conn`, `dns`, `tls`, `assertion` (body assertion mismatch), `other`. Up to 5 deduplicated representative messages appear in `error_samples`.
- **Memory & latency accuracy**: Latency tracking keeps exact samples up to 16,384 responses and automatically spills into a lock-free ~36 KB logarithmic histogram (<1% max relative error) for long soak tests. A reusable worker pool, pre-parsed static requests, and pooled trace/assertion buffers keep client overhead minimal.
- **Terminal color & histogram**: ANSI colors and the ASCII latency distribution chart appear only on interactive TTYs (`NO_COLOR` and `TERM=dumb` disable them).
