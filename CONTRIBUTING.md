# Contributing

Thanks for your interest in contributing to Observer!

## Quick Start

1. Fork the repo and create a feature branch.
2. Follow the local setup in [QUICKSTART.md](QUICKSTART.md).
3. Run `make bootstrap` to install the pinned toolchain and web dependencies.
4. Make your changes with clear commit messages.
5. Run `mise run ci` before opening a pull request.
5. Open a pull request with a concise description.

## Code Style

- Go: run `mise run fmt:go` and `mise run lint:go` when relevant.
- Web UI: run `mise run //components/web:fmt`, `mise run //components/web:lint`, and `mise run //components/web:test` (or `mise run :fmt`, `:lint`, `:test` from inside `components/web`).
- Copy `.env.example` to `.env` for local service settings; use an ignored `mise.local.toml` for machine-specific mise overrides.
- Run `mise exec -- hk check --all` to check formatting across the repository.

After a Go toolchain upgrade, if an existing mise-installed analyzer reports a
Go version mismatch, rebuild it with the pinned compiler:

```bash
mise install --locked --force \
  go:github.com/golangci/golangci-lint/v2/cmd/golangci-lint \
  go:golang.org/x/vuln/cmd/govulncheck
```

## Testing

- Unit tests: `mise run test`
- PostgreSQL and NATS integration tests: `mise run test:integration`
- Formatting and lint: `mise run fmt:check` and `mise run lint`

The Go test suite also runs the S3 driver integration test against a pinned
RustFS container unless `-short` is passed.

## Security

For vulnerabilities, please follow [SECURITY.md](SECURITY.md).
