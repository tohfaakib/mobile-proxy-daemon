# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added
- Configuration validation (`Config.Validate`, `ModemConfig.Validate`, `ProxyUser.Validate`) and `-validate-config` CLI flag.
- Configurable 3proxy authentication (`proxy_users` in `config.json`) generating `auth strong` with `0600` file permissions.
- Configurable `haproxy_bind_addr` (defaults to `127.0.0.1:41234`) and `API_BIND_ADDR` (defaults to `127.0.0.1`).
- Unauthenticated `GET /healthz` endpoint reporting total and online modem counts.
- `last_error` field on modem API snapshots when rotation or recovery fails.
- Graceful `SIGINT`/`SIGTERM` shutdown draining HTTP connections and stopping background workers cleanly.
- Structured logging via Go standard library `log/slog`.
- Unit, mock, and race-detector test suite across `config`, `haproxy`, `modem`, `scheduler`, and `api` packages.
- GitHub Actions CI (`go test -race`, `go vet`, `gofmt`, Linux ARM64/ARMv7/AMD64 builds, `govulncheck`) and tag-triggered release workflow.
- Example configuration files (`config.example.json`, `.env.example`) and open-source governance docs.

### Changed
- Replaced shell-interpolated `bash -c` networking commands with direct `exec.CommandContext` calls and pure Go parsing of `ip` output.
- Replaced `ip route add` with `ip route replace` and idempotent `ip rule add` checks.
- Updated API authentication to use constant-time token comparison and fail closed (`503`) when `API_SECRET_KEY` is unset (unless `ALLOW_UNAUTHENTICATED_API=true` is explicitly configured).
- Added socket timeouts and reply error checks to HAProxy Unix socket client.
- Added HTTP status checks, response size caps, and Huawei XML `<error>` detection to the HiLink client.
- Switched `config.json`, `haproxy.cfg`, and `3proxy.cfg` writes to atomic temp-file renames.
- Removed tracked IDE files (`.idea/`) and machine-specific paths from `system-configs/proxy-rotator.service`.

### Fixed
- **Critical**: Failed modem rotations no longer clear HAProxy maintenance mode; failed modems stay out of the active pool until `Recover()` succeeds.
- Eliminated duplicate `SetMaintenance(false)` call on successful rotation.
- Fixed potential data race on `cfg.Modems` during concurrent `POST`/`DELETE /api/modems` requests.
- Fixed `go.mod` marking `github.com/joho/godotenv` as indirect and updated toolchain target to supported Go 1.26/1.27.
- Fixed scheduler stalling if HAProxy reloads/restarts and resets `stot` session counters to 0.
- Tracked API-triggered and scheduler-triggered background rotation/recovery goroutines in graceful shutdown `WaitGroup`.
- Added MIT `LICENSE`.
