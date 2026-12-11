# Contributing to `mobile-proxy-daemon`

Thank you for your interest in contributing! This project aims to stay lightweight, reliable, and easy to operate on resource-constrained Linux devices such as Raspberry Pi 4.

## Development Setup

- Go 1.26+ (CI tests on Go 1.26 and Go 1.27)
- No physical Raspberry Pi or Huawei modems are required to run the automated unit test suite — external collaborators (Huawei HiLink HTTP API, HAProxy Unix socket, Linux `ip`/`dhclient` commands, 3proxy) are abstracted behind interfaces and covered by mocks.

```bash
# Run all unit tests with race detection
go test -v -race -cover ./...

# Run static analysis and formatting checks
go vet ./...
gofmt -l .

# Validate the example configuration
go run . -config config.example.json -validate-config

# Cross-compile for Raspberry Pi 4 (ARM64)
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o proxy-rotator .
```

## Pull Request Guidelines

1. Branch from `main` using a descriptive name (e.g., `fix/lte-timeout-handling` or `feat/prometheus-metrics`).
2. Keep changes focused and lightweight — avoid adding heavy dependencies unless clearly justified.
3. Add or update unit tests for any behavioral change.
4. Clearly note in your PR description whether changes were verified with mock tests only or also on physical hardware (include modem model and OS).
5. Never commit real `.env` files, `config.json` credentials, or machine-specific paths.

## Reporting Issues

Use the GitHub issue templates for bug reports and feature requests. For security vulnerabilities, see [SECURITY.md](SECURITY.md).
