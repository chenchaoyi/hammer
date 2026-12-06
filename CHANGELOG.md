# Changelog

All notable changes to `hammer` are documented in this file.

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
