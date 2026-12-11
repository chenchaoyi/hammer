# Changelog

All notable changes to `hammer` are documented in this file.

## [v1.10.0] - 2026-12-11

### Performance
- **Reflection-free fast template compiler (`profile/fast_template.go`)**: compiles common built-in helpers (`uuid`, `seq`, `now`, `nowNano`, `randInt`, `randIntRange`, `randString`, `pickOne`, `env`, `pickFile`, `nextFile`, `data`) into a direct bytecode slice writing straight into the pooled scratch buffer while seamlessly falling back to `text/template` for pipelines, trim markers, and conditionals (`BenchmarkProfile_RenderTemplates`: `~7.2µs -> 0.17µs`, `1120 B -> 208 B`, `30 -> 4 allocs/op`).
- **Pre-compiled response body assertions & zero-map dynamic headers (`engine.go`)**: pre-computes `[]byte` needles for `-expect-body-contains`/`-expect-body-not-contains` and pre-sorted/pre-split JSON paths for `-expect-json` once per call instead of per request; eliminates per-request `cleared` map allocation in `applyRequestHeaders` for <= 8 headers.

### Added
- **Root `-json` shorthand flag**: `hammer -url ... -json` (and `-dry-run -json`) now works consistently alongside `probe`, `compare`, `selftest`, and `update -check`.
- **Subcommand help dispatch**: `hammer help <subcommand>` displays help for `probe`, `compare`, `from-curl`, `selftest`, `update`, `completion`, and `version` (and exits `2` on unknown topics).
- **Enhanced `hammer from-curl`**: supports bash/DevTools ANSI-C quoting (`$'...'`), modern `curl --json`, `-G`/`--get` query-string appending for `-d`/`--data`, and `-x`/`--proxy` forwarding in `-format cmd`.
- **Prometheus summary `_sum`**: `/metrics` now emits `hammer_latency_ms_sum` alongside `hammer_latency_ms_count` for full Prometheus summary spec compliance.
- **Complete shell completions**: brings `fish`, `zsh`, and `bash` completions to 100% parity across all main and subcommand flags, guarded by `TestContract_CompletionsCoverMainFlags` and CI `bash -n` syntax validation.

### Fixed
- **Mid-body read errors (`engine.go`)**: truncated/reset response bodies (`io.ErrUnexpectedEOF`) and mid-body client timeouts (`net.Error.Timeout()`) are now properly classified and counted as failures/cancellations instead of silently succeeding as HTTP 200.
- **UTF-8 BOM compatibility (`profile`)**: strips optional leading UTF-8 BOM (`\xef\xbb\xbf`) from JSON profiles and Excel-exported CSV `-data` files.
- **TTY & Markdown formatting**: fixes column misalignment in TTY ASCII latency histograms (multi-byte `█` + ANSI escape codes), `Data in:` summary alignment, colored table headers in `hammer probe` / `hammer compare`, dynamic `Endpoint` column width in `compare`, and `|` / `` ` `` escaping in `compare -output markdown`.
- **Strict CLI input validation**: rejects `NaN`/`±Inf` on `-max-error-rate`, `-max-error-delta`, and `-weight`; rejects negative `-slow` and overflowing `-max-rps` in `probe`; validates rendered URLs/methods upfront in `-dry-run`; validates `-proxy` scheme+host upfront; validates `-mirror` mode on `hammer update`; rejects unexpected positional arguments on `hammer update` and `hammer selftest`.
- **Edge-case safety**: fixes silent `<no value>` when `{{ data "col" }}` evaluates via `text/template` without `-data`, guards `buildJSONReport` against zero-start duration overflow, propagates `f.Close()` errors in `writeJSONReport`, clamps live `tick()` `Pending` >= 0, URL-escapes `update -version` tags and reports `update_available: false` when already on the requested tag, and skips measurement monitor startup if interrupted during `-warmup`.

## [v1.9.0] - 2026-12-08

### Performance
- **Reusable bounded/elastic worker pool (`worker.go`)**: replaces per-request goroutine spawning in both `hammer` and `hammer probe` with zero-allocation worker reuse (`0 B/op, 0 allocs/op` per dispatch).
- **Pre-parsed static requests & zero-alloc profile hot paths**: static `Call` entries pre-parse `*url.URL`, pre-sort `headerList`, and reuse a pre-built `http.Request` template (`User-Agent`, `Content-Type`, `Host`, multi-value headers); `Profile.NextCall()` fast-paths single-call profiles; `execTemplate` pools `*bytes.Buffer`; `newUUIDv4()` uses stack `[36]byte` + `hex.Encode` (template rendering `-35%` bytes, `-37.5%` allocs).
- **Pooled `httptrace` & body-assertion buffers**: consolidates per-request `httptrace` closures into a single race-safe `sync.Pool`-backed `reqTrace` (reused on synchronous keep-alive hits, cutting traced localhost allocs by `20 allocs/op` / `-22.5%`); pools response inspection buffers with zero-copy `bytes.Contains` and `checkExpectJSONBytes`.
- **Shared transport across `hammer probe` steps & explicit connection cleanup**: `hammer probe` reuses one `http.Transport` across warmup and all steps and closes idle connections cleanly on exit via `Counter.Close()`; `MaxIdleConnsPerHost` scales automatically with `-max-concurrency`; hot `Counter` atomics are cache-line padded.
- **Sub-millisecond pacer batching & O(1) histogram bucket lookup**: `runPacedLoop` drains due sub-ms slots inline without redundant timer resets, and `internal/hist` computes `bucketIndex` in O(1) via `math/bits.Len64`.

### Added
- **`-no-trace` flag** (on `hammer` and `hammer probe`): disables per-request `httptrace` phase timings for peak client RPS (`-32.6%` allocs vs `v1.8.0` baseline).
- **`-disable-compression` flag** (on `hammer` and `hammer probe`): disables automatic `Accept-Encoding: gzip` injection and response decompression to save client CPU & memory.
- **Zero-dependency Property-Based Testing (PBT) guardrails** (`pbt_test.go`, `internal/hist/histogram_pbt_test.go`, `profile/profile_pbt_test.go`): 17 randomized & `testing/quick` property suites covering histogram monotonicity/accuracy/concurrency, profile loading/weights/templates/CSV correlation, worker pool conservation, request accounting, `preparedCall` equivalence, pacer schedules, JSON assertions, `compare`/SLO math, and `from-curl` roundtrips.

### Fixed (uncovered by PBT self-audit)
- **`internal/hist`**: ignore `NaN`, clamp negative/extreme/`+Inf` latencies to `[0, 1e9 ms]`, store spilled `sumNs` as `atomic.Uint64`, and clamp concurrent live snapshot `Mean` within `[Min, Max]` to prevent `NaN`/negative overflow corruption.
- **`profile`**: fix signed integer overflow panic in `randIntRange(lo, hi)` for wide ranges using unsigned `uint64` span + `rand.Uint64N`; reject `NaN`/`±Inf` call weights and `totalWeight` overflow; defensively clone caller `headers` map in `SingleCall` so `ApplyDefaultHeaderList` never mutates caller maps.
- **`engine`**: truncate `error_samples` messages on valid UTF-8 rune boundaries (`truncateUTF8`) instead of raw byte offsets.
- **`from-curl` & `pacer`**: support GNU `--option=value` syntax (`--url=`, `--request=`, `--header=`, `--data-raw=`, etc.) in `hammer from-curl`; guard negative elapsed time and stage duration overflow in `pacer.go`.

## [v1.8.0] - 2026-12-06

### Added
- **Adaptive capacity probing (`hammer probe -adaptive`)**: exponentially doubles RPS until the first SLO failure, then binary-searches down to `-precision` (default `-step-rps`) to pinpoint the breaking point in O(log N) steps.
- **Enhanced `hammer compare`**: per-endpoint (`per_call`) diff matching by `Name` or `Method + URL`, plus `-output markdown` for GitHub Actions `$GITHUB_STEP_SUMMARY` and PR comments.
- **Structured JSON response assertions**: repeatable `-expect-json 'path=value'` CLI flag and per-call `ExpectJSON` map supporting dot-separated keys and array indices (`code=0`, `data.items.0.id=42`) using stdlib `encoding/json` (`UseNumber`).
- **`hammer from-curl` subcommand**: converts browser DevTools / Postman `curl` commands (from stdin or args) into a `hammer` JSON profile or `-format cmd` CLI command.
- **Official JSON Schemas**: `schemas/profile.schema.json` and `schemas/report.schema.json` (Draft 2020-12) for IDE autocomplete/validation and strict Agent consumption.
- **Native Homebrew shell completions**: GoReleaser now generates and bundles `bash`, `zsh`, and `fish` completions inside release archives and `Casks/hammer.rb`.
- **Lock-free histogram hot path & Go benchmarks**: `internal/hist` switches to lock-free `atomic.Uint64` buckets after spilling beyond exact mode, backed by `Benchmark*` tests in `internal/hist/histogram_test.go` and `bench_test.go`.

## [v1.7.0] - 2026-12-06

### Added
- **O(1) bounded-memory latency histogram** (`internal/hist`): exact nearest-rank percentiles up to 16,384 samples, transparently spilling into a ~24 KB logarithmic histogram (<1% max relative error) for multi-million-request soak tests, shared by both global and per-call metrics.
- **High-precision deadline pacer + dynamic load shaping**: replaces raw `time.NewTicker` for accurate high-RPS pacing and adds `-ramp-up <duration>` and `-stages "<rps>:<dur>,..."`.
- **`hammer probe` subcommand**: automated capacity / breaking-point discovery that steps RPS upward until an SLO fails or `-max-rps` is reached, reporting `max_safe_rps` and `breaking_rps` in text or `-output json`.
- **`httptrace` phase timing & byte throughput**: reports `timing_ms` (`dns_avg_ms`, `conn_avg_ms`, `tls_avg_ms`, `ttfb_avg_ms`, `transfer_avg_ms`, `reused_conns`), `bytes_sent`, `bytes_received`, and `throughput_mb_per_sec`.
- **Business-level response assertions**: `-expect-body-contains`, `-expect-body-not-contains`, and per-call `ExpectStatus`, `ExpectContains`, `ExpectNotContains` (failures recorded under category `"assertion"` and `error_samples`).
- **CSV & file data pools**: `-data <file.csv>` with per-request correlated `{{ data "col" }}` expansion across URL/Body/Headers, plus cached `{{ pickFile "path" }}` and round-robin `{{ nextFile "path" }}` template helpers.
- **Protocol, mTLS & multi-value headers**: `-http1`, `-disable-keepalive`, `-cert` / `-key` / `-cacert`, and multi-value repeatable `-header` support.
- **Prometheus `/metrics` endpoint** alongside `/stats` when `-stats-addr` is enabled.
- **TTY ASCII latency distribution histogram** in interactive text reports (kept off in pipes/CI/plain mode).
- **`hammer completion <bash|zsh|fish>`** shell completion generator.
- **Enhanced local chaos/benchmark server** (`cmd/testserver`): adds `-addr` flag and `/bench?delay=&jitter=&status=&error_rate=&size=`.
- **Restructured documentation & grouped `hammer -h` help**: concise task-indexed `README.md` with dedicated guides in `docs/` (`flags.md`, `profiles-and-templates.md`, `workflows.md`, `json-schema.md`) and updated `skills/hammer/SKILL.md`.

## [v1.6.0] - 2026-12-06

### Added
- `hammer compare [options] <baseline.json> <current.json>` subcommand to diff two JSON reports and gate CI/agents on latency regression (`-max-p50/p95/p99-regression`), throughput drop (`-max-rps-drop`), and error-rate delta (`-max-error-delta`), with both text and `-output json` output.
- `-warmup <duration>` flag to send unrecorded warmup traffic before measuring metrics and evaluating SLOs.
- `-requests` / `-n <count>` flag to stop after dispatching an exact number of measured requests.
- `-drain <duration>` flag to gracefully wait for in-flight requests after `-duration` or `-requests` completes.
- `-dry-run` flag (text and `-output json`) to validate profiles, check weights, and preview rendered requests without sending network traffic.
- `-body @path` support to load request payloads from a file (use `@@` to send a literal `@` prefix).
- Global `-header` flags now merge as default headers onto `-profile` calls (per-call headers take precedence).
- Optional `Name` field on profile `Call` entries, plus per-call `errors`, `p50_ms`, `p95_ms`, and `p99_ms` metrics in both JSON and text reports.
- New template functions: `{{ env "VAR" }}` and `{{ seq }}` (monotonic request sequence counter).
- Representative `error_samples` (up to 5 deduplicated error messages with counts) in JSON and text reports.
- JSON format support on live `/stats` endpoint (`?format=json` or `Accept: application/json`).
- Explicit default `User-Agent: hammer/<version>` header (overridable via `-header` / profile `Headers`).

### Fixed
- Run the per-second progress monitor on its own goroutine so a saturated `-max-concurrency` semaphore never stalls live logging.
- Include `Duration`, `RPS`, and `Errors` percentage in the human-readable text Summary.
- Refactor `hammer.go` into focused files (`hammer.go`, `engine.go`, `report.go`, `slo.go`) for readability and maintainability.

## [v1.5.0] - 2026-12-06

### Fixed
- Preserve original casing for custom `Type` / `-content-type` values (e.g., `application/xml`, `multipart/form-data; boundary=...`) instead of uppercasing them, and apply `Content-Type` whenever a request body is present (including `DELETE`).
- Fail latency SLO checks (`-max-p50`, `-max-p95`, `-max-p99`) with reason `"no successful samples"` instead of falsely passing with `0ms` when all requests failed.
- Wait for in-flight request goroutines via `sync.WaitGroup` on shutdown before building the final report, ensuring `sent == received + errors + canceled` and consistent numbers between stdout and `-json-out` without sorting latency samples twice.
- Apply `Host` headers to `req.Host` so virtual hosts behind an IP/ingress work as expected.
- Enable `ForceAttemptHTTP2: true` on `http.Transport` so HTTPS requests are not downgraded to HTTP/1.1.
- Guard `randInt` and `randIntRange` template functions against invalid bounds (return error instead of panicking) and reject profiles missing `Method` or `URL` or containing trailing JSON garbage.
- Fix `hammer update` stderr color stream selection (`pe` instead of `po`), clean up downloaded temporary archive/checksum files, and validate mirror payloads (gzip/zip/`SHA256SUMS`) before accepting a mirror response.
- Fix license documentation mismatch in `README.md` (MIT License, matching `LICENSE`).

### Added
- Template expansion (`{{ uuid }}`, `{{ randInt N }}`, etc.) for HTTP header values in both `-header` and profile `Headers`.
- `-no-redirect` flag to inspect HTTP 3xx responses directly without following redirects.
- `-max-concurrency` flag to bound in-flight requests against slow targets.
- `hammer version` and `hammer help` subcommands, `-output json` support on `hammer selftest`, and `-json` / `-output json` support on `hammer update -check`.
- `GITHUB_TOKEN` / `GH_TOKEN` support in `hammer update` and a Homebrew detection notice when running `hammer update` on a Homebrew-managed binary.
- Validation for negative duration/concurrency/threshold flags and unexpected positional arguments (with a `-url` hint).
- Atomic binary installation and clearer permission errors in `install.sh`.
- Tool-agnostic agent & contributor workflows: `AGENTS.md`, `skills/hammer/SKILL.md`, `CONTRIBUTING.md`, PR template, and multi-OS CI (`ubuntu`, `macos`, `windows`) with `gofmt`, `shellcheck`, `goreleaser check`, and `selftest` smoke verification.
- Updated `.goreleaser.yaml` to use Homebrew `postflight_steps` (`hooks.post.install_steps`) and consistent `v`-prefixed version injection.

## [v1.4.0] - 2026-06-24

### Added
- `hammer selftest` in-process smoke-test subcommand (`-json` supported).
- JSON-array profile support in addition to concatenated object streams.
- Homebrew distribution via `chenchaoyi/homebrew-tap` and GoReleaser release pipeline.

## [v1.3.0] - 2026-06-24

### Added
- `hammer update` self-update subcommand with checksum verification and mirror fallback.

## [v1.2.0] - 2026-06-19

### Added
- Branded CLI release installer (`install.sh`) with mirror fallback and TTY-aware ANSI colors.

## [v1.1.0] - 2026-06-18

### Added
- Agent-friendly zero-config `-url` mode, stdin profile (`-profile -`), `-output json` stdout reporting, and SLO assertions with stable exit codes (`0`/`1`/`2`/`3`).

## [v1.0.0] - 2026-05-16

### Added
- Initial modernized Go HTTP(S) load generator release with weighted profiles, templating, latency percentiles, and cross-platform binaries.
