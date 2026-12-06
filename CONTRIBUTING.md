# Contributing to hammer

Thanks for contributing to `hammer`! This guide applies to both human contributors and AI coding agents (see also [AGENTS.md](AGENTS.md)).

## Requirements

- Go 1.24+
- Optional for release/installer checks: `goreleaser`, `shellcheck`

`hammer` intentionally keeps **zero external Go dependencies** (`go.mod` is stdlib-only). Please discuss before introducing any third-party module.

## Local Development

```sh
# Format and lint
gofmt -w .
go vet ./...

# Run the full test suite with the race detector
go test -race -count=1 -cover ./...

# Build and run the built-in smoke test
go build -o hammer .
./hammer selftest -output json

# Optional local benchmark server (:9000)
go run ./cmd/testserver
```

## Branch & Commit Conventions

- Create focused branches from `master` using descriptive prefixes (`feat/`, `fix/`, `docs/`, `ci/`, `chore/`).
- Use clear, imperative commit messages (Conventional Commits style, e.g., `fix: preserve custom Content-Type casing`).
- Keep PRs small and include unit or integration tests for bug fixes and new flags.

## Compatibility Checklist

Before opening a PR, verify:

1. **Exit codes** (`0` ok, `1` SLO failed, `2` usage error, `3` setup error) remain stable.
2. **`-output json` stdout** stays strictly valid JSON (all logs/diagnostics go to stderr).
3. **Plain text output** stays free of ANSI escape codes when stdout/stderr is not a TTY or `NO_COLOR` is set.
4. **Release asset names** (`hammer-<os>-<arch>.tar.gz`, `.zip`, `SHA256SUMS`, `install.sh`) remain compatible with `install.sh`, `hammer update`, and `chenchaoyi/homebrew-tap`.
5. **Documentation** (`README.md`, `AGENTS.md`, `skills/hammer/SKILL.md`, `CHANGELOG.md`) reflects any user-visible changes.

## Releasing

Releases are automated via `.github/workflows/release.yml` and `.goreleaser.yaml`:

1. Ensure `master` CI is green and `CHANGELOG.md` is updated.
2. Validate release config locally (optional):
   ```sh
   goreleaser check
   goreleaser release --snapshot --clean --skip=publish
   ```
3. Push an annotated SemVer tag:
   ```sh
   git tag -a vX.Y.Z -m "vX.Y.Z"
   git push origin vX.Y.Z
   ```
4. Verify the GitHub Release assets and the updated `Casks/hammer.rb` in `chenchaoyi/homebrew-tap`.
