<p align="center">
  <img src="assets/hammer-logo.svg" alt="hammer — HTTP load generator" height="88">
</p>

[![ci](https://github.com/chenchaoyi/hammer/actions/workflows/ci.yml/badge.svg)](https://github.com/chenchaoyi/hammer/actions/workflows/ci.yml)
[![release](https://img.shields.io/github/v/release/chenchaoyi/hammer?logo=github&label=release)](https://github.com/chenchaoyi/hammer/releases/latest)
[![license](https://img.shields.io/github/license/chenchaoyi/hammer)](LICENSE)

Lightweight, zero-dependency, single-binary HTTP(S) load generator written in Go — built to be driven by **humans and AI agents** alike.

- [Quick start](#quick-start) · [Common tasks](#what-do-you-want-to-do) · [Install & update](#install) · [For AI agents](#for-ai-agents) · [Documentation](#documentation) · [Development](#development)

## Quick start

```shell
# 1. Zero-config: hit one URL at 50 RPS for 10s
hammer -url https://httpbin.org/get -rps 50 -duration 10s

# 2. Weighted traffic mix from a profile (or stdin via `-profile -`)
hammer -profile profiles/httpbin.json -rps 50 -duration 10s

# 3. CI / Agent SLO gate: clean JSON on stdout, exit 1 on violation
hammer -url https://api.example.com/health -rps 100 -duration 30s \
       -output json -quiet -max-error-rate 0.01 -max-p99 500ms
```

## What do you want to do?

Pick a task — jump into the linked guide for full options and examples:

| Goal | Command | Guide |
|---|---|---|
| Preview rendered requests before hitting target | `hammer -profile p.json -dry-run` | [Workflows](docs/workflows.md#dry-run-preview) |
| Warm up caches/JIT, run exact count, drain cleanly | `hammer -url URL -warmup 3s -n 500 -rps 100 -drain 5s` | [Workflows](docs/workflows.md#warmup-exact-requests--graceful-drain) |
| Ramp up or run staged load | `hammer -url URL -stages "20:10s,50:20s,100:20s"` | [Workflows](docs/workflows.md#ramp-up--staged-load) |
| Find max safe RPS within SLOs automatically | `hammer probe -adaptive -url URL -start-rps 20 -max-rps 2000 -max-p99 200ms` | [Workflows](docs/workflows.md#capacity-discovery-hammer-probe) |
| Diff baseline vs current (text, JSON, or PR Markdown) | `hammer compare -max-p99-regression 15% -output markdown base.json curr.json` | [Workflows](docs/workflows.md#baseline-regression-gate-hammer-compare) |
| Catch "HTTP 200" business-logic errors (JSON/substring) | `hammer -url URL -expect-json 'code=0' -expect-json 'data.ok=true'` | [Flags](docs/flags.md#assertions--slos) |
| Convert a DevTools/Postman `curl` command to a profile | `pbpaste \| hammer from-curl` (`-format cmd` for CLI) | [Workflows](docs/workflows.md#import-from-curl-hammer-from-curl) |
| Inject real CSV rows or file lines into requests | `hammer -url 'https://api/u/{{ data "id" }}' -data users.csv` | [Profiles & Templates](docs/profiles-and-templates.md#csv--file-data-pools) |
| Send payload from file, custom `Host`, or mTLS | `hammer -url URL -method POST -body @req.json -header 'Host: api.local'` | [Flags](docs/flags.md#protocol--security) |
| Scrape live JSON stats or Prometheus metrics | `hammer -url URL -duration 5m -stats-addr :9001` (`/stats?format=json`, `/metrics`) | [Workflows](docs/workflows.md#live-monitoring--prometheus) |
| Enable shell Tab completion (automatic via Homebrew) | `eval "$(hammer completion zsh)"` (`bash` / `zsh` / `fish`) | [Workflows](docs/workflows.md#shell-completion) |

## Install

### Homebrew (macOS & Linux)

```shell
brew install chenchaoyi/tap/hammer
hammer version
```

Or tap once: `brew tap chenchaoyi/tap && brew install hammer`. Upgrade anytime with `brew upgrade hammer`.

### Install script (macOS & Linux)

```shell
curl -fsSL https://github.com/chenchaoyi/hammer/releases/latest/download/install.sh | sh
hammer version
```

Installs to `/usr/local/bin` (when writable) or `$HOME/.local/bin` after verifying `SHA256SUMS`. Customize the directory with `HAMMER_INSTALL_DIR="$HOME/bin"`.

**Mirror fallback** (when direct GitHub downloads are slow or blocked):

```shell
# Use mirror chain directly (HAMMER_INSTALL_MIRROR accepts: auto | github | ghproxy | https://proxy/)
curl -fsSL https://github.com/chenchaoyi/hammer/releases/latest/download/install.sh | HAMMER_INSTALL_MIRROR=ghproxy sh

# Or bootstrap install.sh itself via mirror
curl -fsSL https://ghfast.top/https://github.com/chenchaoyi/hammer/releases/latest/download/install.sh | HAMMER_INSTALL_MIRROR=ghproxy sh
```

### Manual binary or from source

Download prebuilt static binaries (`linux/{amd64,arm64}`, `darwin/{amd64,arm64}`, `windows/amd64`) + `SHA256SUMS` from the [latest release](https://github.com/chenchaoyi/hammer/releases/latest), or build with Go 1.24+:

```shell
git clone https://github.com/chenchaoyi/hammer && cd hammer
go build -o hammer .
```

### Self-update & self-test

```shell
hammer update                   # download latest release, verify SHA256, replace atomically
hammer update -check -json      # machine-readable update check (honors GITHUB_TOKEN / GH_TOKEN)
hammer selftest -output json    # offline end-to-end smoke test (no external target needed)
```

> If installed via Homebrew, prefer `brew upgrade hammer` instead of `hammer update`.

## For AI agents

`hammer` is built so any autonomous agent (Codex, Antigravity, Cursor, Copilot, OpenCode, Claude, …) can load-test, discover capacity limits, and gate regressions **without temp files or scraping human prose**:

- **Clean stream separation**: `-output json` writes strictly valid JSON to **stdout**; all progress logs, warnings, and errors go to **stderr**.
- **Built-in Agent Skill**: [skills/hammer/SKILL.md](skills/hammer/SKILL.md) packages recipes, safety guardrails, and output interpretation in the open Agent Skills format.
- **Repository instructions**: [AGENTS.md](AGENTS.md) documents codebase invariants and verification steps for coding agents contributing to this repo.

### Stable exit codes

| Code | Meaning |
|---|---|
| `0` | Completed; all configured SLO / regression checks passed (or none configured) |
| `1` | Completed, but an SLO threshold, regression gate, `selftest`, or `probe` at `start-rps` failed |
| `2` | Usage / flag / argument validation error |
| `3` | Setup or I/O error (profile/CSV load, TLS cert load, listener bind, file read/write, update failure) |

### Key capabilities at a glance

- **High-scale engine**: Reusable bounded/elastic worker pool, pre-parsed static requests, pooled `httptrace` & body-assertion buffers, lock-free O(1) hybrid latency histogram (exact up to 16,384 samples, ~36 KB log-linear buckets beyond), high-precision sub-ms deadline pacing, and peak-RPS flags (`-no-trace`, `-disable-compression`).
- **Per-endpoint visibility**: per-call `name`, `count`, `errors`, `avg_rt_sec`, `p50_ms`/`p95_ms`/`p99_ms`, plus deduplicated `error_samples`.
- **TTY-aware presentation**: colorized output + ASCII latency distribution histogram in interactive terminals; byte-stable plain text for pipes, CI, `NO_COLOR`, and tests.

## Documentation

| Document | Covers |
|---|---|
| [docs/flags.md](docs/flags.md) | Complete CLI flag reference grouped by task + behavior notes |
| [docs/profiles-and-templates.md](docs/profiles-and-templates.md) | Weighted profiles, per-call assertions, template functions, CSV & file data pools |
| [docs/workflows.md](docs/workflows.md) | `hammer probe`, `hammer compare`, `-stages`/`-ramp-up`, `-dry-run`, `/stats` & Prometheus `/metrics`, `testserver`, completions |
| [docs/json-schema.md](docs/json-schema.md) | Exact JSON report schemas + [schemas/](schemas/) (`profile.schema.json`, `report.schema.json`) |
| [skills/hammer/SKILL.md](skills/hammer/SKILL.md) | Open-standard Agent Skill for driving `hammer` |
| [CHANGELOG.md](CHANGELOG.md) | Release history |

Run `hammer -h` (or `hammer help <subcommand>` / `hammer <subcommand> -h`) anytime for grouped inline help.

## Development

Requires Go 1.24+ (stdlib-only, zero external dependencies). See [CONTRIBUTING.md](CONTRIBUTING.md) and [AGENTS.md](AGENTS.md).

```shell
go vet ./...
go test -race -count=1 -cover ./...
go run ./cmd/testserver          # local benchmark/chaos target on :9000 (/hello, /hello_in_json, /bench)
```

### Cutting a release

Pushing an annotated `v*` tag triggers [.github/workflows/release.yml](.github/workflows/release.yml) + [GoReleaser](.goreleaser.yaml) to build all 5 targets, publish archives + `SHA256SUMS` + `install.sh`, and update `Casks/hammer.rb` in `chenchaoyi/homebrew-tap`:

```shell
git tag -a v1.9.0 -m "v1.9.0"
git push origin v1.9.0
```

## Layout

```
hammer.go              # CLI entrypoint, grouped help, dry-run, load loop orchestration
engine.go              # HTTP client/mTLS, prepared requests, pooled httptrace & assertions
worker.go              # Reusable bounded/elastic worker pool (0-alloc dispatch)
pacer.go               # High-precision deadline pacer, -ramp-up, and -stages schedules
report.go              # Text/JSON reporting, TTY ASCII histogram, /stats & Prometheus /metrics
slo.go                 # SLO threshold evaluation and `hammer compare`
probe.go               # `hammer probe` linear & adaptive capacity discovery
fromcurl.go            # `hammer from-curl` curl-to-profile/CLI converter
completion.go          # `hammer completion` (bash / zsh / fish)
color.go               # TTY-gated ANSI color helpers
selftest.go            # `hammer selftest` in-process smoke test
update.go              # `hammer update` self-updater with mirror & checksum verification
install.sh             # POSIX sh release installer with mirror fallback & atomic install
internal/hist/         # Hybrid exact + lock-free O(1) logarithmic latency histogram
profile/               # Weighted profile parser, templates, CSV/file data pools
profiles/              # Example traffic profiles
schemas/               # JSON Schema files (profile.schema.json, report.schema.json)
cmd/testserver/        # Local benchmark & chaos HTTP target (/hello, /hello_in_json, /bench)
docs/                  # Focused user & JSON schema documentation
skills/hammer/         # Open-standard Agent Skill
```

## License

MIT — see [LICENSE](LICENSE).
