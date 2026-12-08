# AGENTS.md

Shared engineering instructions for any coding agent or human contributor working on `hammer`.

## Project Overview

`hammer` is a lightweight, single-binary HTTP(S) load generator written in Go (`go 1.24`, **standard library only** — zero external dependencies in `go.mod`). It is designed to be ergonomic for both interactive human use and autonomous automation/AI agents.

## Architecture & Layout

- `hammer.go` — CLI entrypoint, subcommand dispatch (`probe`, `compare`, `from-curl`, `selftest`, `update`, `completion`, `version`, `help`), grouped help, flag parsing, `-dry-run`, warmup/requests/drain load orchestration.
- `engine.go` — `Counter`, HTTP/mTLS/HTTP1.1/keep-alive transport (`-disable-compression`, `-no-trace`), pre-parsed static `preparedCall`, pooled `reqTrace` `httptrace` breakdown, pooled body-assertion buffers (`-expect-json`), error classification & UTF-8 safe `error_samples`, live `tick()` monitor.
- `worker.go` — reusable bounded/elastic `workerPool` (0-alloc dispatch, graceful `WaitTasks()` + `Close()`).
- `pacer.go` — high-precision deadline pacer (with sub-ms batch drain) + `-ramp-up` and `-stages` rate schedules.
- `report.go` — `JSONReport`, text/JSON summary rendering, TTY ASCII latency histogram, per-call breakdown, live `/stats` (text + JSON) & Prometheus `/metrics` handlers.
- `slo.go` — SLO threshold evaluation and `hammer compare` (global + per-call diff, text / JSON / Markdown).
- `probe.go` — `hammer probe` linear & `-adaptive` (exponential + binary search) capacity discovery.
- `fromcurl.go` — `hammer from-curl` curl-to-profile/CLI converter.
- `completion.go` — `hammer completion` (`bash`, `zsh`, `fish`).
- `color.go` — TTY-gated ANSI color helpers (`NO_COLOR` / `TERM=dumb` aware). Plain mode must stay byte-stable.
- `selftest.go` — `hammer selftest` in-process smoke test (no network required).
- `update.go` — `hammer update` self-updater with GitHub release lookup, mirror fallback, checksum verification, and atomic replacement.
- `internal/hist/` — hybrid exact + lock-free O(1) bounded-memory logarithmic latency histogram shared by `Counter` and `profile.Call`.
- `profile/profile.go` — weighted traffic profile parser, `Name`/per-call metrics, `ExpectStatus`/`ExpectContains`/`ExpectNotContains`/`ExpectJSON`, multi-value default headers, CSV `-data` pools, and `text/template` expansion (`uuid`, `randInt`, `randIntRange`, `randString`, `pickOne`, `now`, `nowNano`, `env`, `seq`, `pickFile`, `nextFile`, `data`).
- `schemas/` — JSON Schema Draft 2020-12 files (`profile.schema.json`, `report.schema.json`).
- `profiles/` — example traffic profiles (valid JSON arrays).
- `cmd/testserver/` — local HTTP benchmark & chaos target (`/hello`, `/hello_in_json`, `/bench`).
- `docs/` — modular user guides (`flags.md`, `profiles-and-templates.md`, `workflows.md`, `json-schema.md`).
- `install.sh` — POSIX `sh` installer with mirror fallback, archive/checksum validation, and atomic install.
- `.goreleaser.yaml` & `.github/workflows/` — 3-OS CI matrix, lint checks, cross-platform builds, and Homebrew tap (`chenchaoyi/homebrew-tap`) publishing.
- `skills/hammer/SKILL.md` — open-standard Agent Skill teaching external agents how to drive `hammer`.

## Core Invariants (Do Not Break)

1. **Zero external Go dependencies**: Keep `go.mod` stdlib-only unless explicitly approved.
2. **Clean stream separation**:
   - In `-output json` (and `selftest -output json` / `update -check -json`), **stdout** must contain only valid JSON. All progress, warnings, and diagnostic logs go to **stderr**.
   - Never leak ANSI color codes to non-TTY streams; use `po()` only for `os.Stdout` and `pe()` only for `os.Stderr`.
3. **Stable exit codes**:
   - `0` — run completed and all configured SLO checks passed (or none configured)
   - `1` — run completed but one or more SLO checks failed (including 0 successful samples on a latency check)
   - `2` — usage / flag / argument validation error
   - `3` — setup / runtime I/O error (profile load, listener bind, report write, update failure)
4. **Release asset contract** (shared by `.goreleaser.yaml`, `install.sh`, `update.go`, and `install_test.go`):
   - Archive names: `hammer-<os>-<arch>.tar.gz` (macOS/Linux) and `hammer-<os>-<arch>.zip` (Windows)
   - Checksum file: `SHA256SUMS` (sha256sum format, including `install.sh`)
   - Attached installer: `install.sh`
   - Binary inside archive: `hammer` (or `hammer.exe` on Windows)
   - Homebrew cask: `Casks/hammer.rb` in `chenchaoyi/homebrew-tap`

## Verification Commands

Run these before finishing any change:

```sh
gofmt -l .
go vet ./...
go test -race -count=1 -cover ./...
go build -o /tmp/hammer . && /tmp/hammer selftest -output json && rm -f /tmp/hammer
```

If `.goreleaser.yaml` or release workflows changed, also validate:

```sh
goreleaser check
goreleaser release --snapshot --clean --skip=publish
```

If `install.sh` changed, run `shellcheck install.sh` (when installed) and `go test -run TestInstallScript ./...`.

## Workflow & Conventions

- Branch naming: use descriptive, tool-agnostic branches such as `feat/<topic>`, `fix/<topic>`, `docs/<topic>`, `ci/<topic>`, `chore/<topic>`.
- Commits: concise imperative summaries (Conventional Commits style preferred, e.g., `fix: ...`, `feat: ...`, `docs: ...`, `ci: ...`).
- Keep `README.md`, `CHANGELOG.md`, `skills/hammer/SKILL.md`, and tests in sync when changing flags, JSON schema, or behavior.
- Releases are cut by pushing a `vX.Y.Z` annotated tag after `master` CI is green; `.github/workflows/release.yml` builds releases and updates `chenchaoyi/homebrew-tap`.
