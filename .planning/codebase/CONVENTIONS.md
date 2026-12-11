---
last_mapped_commit: 1bf7b33118d02afb1752fefffd034091ebdcdca8
last_mapped_at: 2026-12-11
---
# Coding Conventions

**Analysis Date:** 2026-12-11

## Naming Patterns

**Files:**
- Go files use lowercase package-oriented names, with `_test.go` for tests; examples include `internal/control/control.go`, `internal/model/config.go`, and `cmd/dellfanctl/status_cmd.go`.
- Deployment/template files retain the ecosystem's naming conventions, while application code is organized by package under `internal/`.

**Functions:**
- Exported Go functions and types use PascalCase with doc comments for package/API concepts; unexported helpers use camelCase (`newLogger`, `parseCurve`, `rampToward`).
- Constructors conventionally use `New`/`NewWithOptions` (`internal/control/control.go`, `internal/webui/server.go`).

**Variables:**
- Local variables and parameters use short descriptive camelCase (`configPath`, `dryRun`, `sensorIDs`).
- Initialisms remain uppercase in Go identifiers (`IPMI`, `MQTT`, `HTTP`, `JSON`, `RPM`, `EMA`).
- YAML/JSON fields use explicit snake_case tags in model structs (`internal/model/config.go`).

**Types:**
- Domain enums are named string types with constants (`SensorClass`, `SensorSource`, `AggregationMode` in `internal/model/config.go`).
- Interfaces describe narrow boundaries for backends and integrations (`internal/webui/server.go`, `internal/reporting/reporting.go`).
- State-bearing services use structs with dependencies and a constructor.

## Code Style

**Formatting:**
- Go formatting follows `gofmt`; no repository-specific formatter configuration was detected.
- Standard library imports precede the module's internal imports, with blank-line grouping (`cmd/dellfanctl/main.go`).
- Prefer early returns and compact guard clauses; multiline composite literals are formatted in standard Go style.

**Linting:**
- CI runs `go vet ./...` before tests (`.github/workflows/release.yml`).
- No separate golangci-lint, staticcheck, or lint configuration was detected.
- Keep code compatible with Go 1.24.4 as declared in `go.mod`.

## Import Organization

**Order:**
1. Standard library packages.
2. Third-party packages such as `gopkg.in/yaml.v3`.
3. Local module packages under `dellfanctl/internal/...`.

**Path Aliases:**
- No aliases were detected; imports use the module path directly (`dellfanctl/internal/model`).

## Error Handling

**Patterns:**
- Return errors from library and command helpers; the CLI top-level handler prints `error:` and exits nonzero (`cmd/dellfanctl/main.go`).
- Add operation context and wrap underlying errors with `%w`, preserving causes (`internal/model/io.go`, `internal/execx/execx.go`).
- Validate configuration explicitly and report field/domain context (`internal/model/config.go`).
- Treat safety-critical failures conservatively: keep iDRAC automatic mode, log the reason, and return/propagate the error (`internal/control/control.go`).
- Use sentinel errors only where callers need classification; most errors are contextual formatted errors.

## Logging

**Framework:** `log/slog` (`cmd/dellfanctl/main.go`, `internal/control/control.go`).

**Patterns:**
- Inject a logger into services; default to `slog.Default()` when nil (`internal/app/app.go`, `internal/webui/server.go`).
- Use structured key/value attributes such as `"error", err`, `"sensor", id`, and `"topic", topic`.
- Use Info for lifecycle/state transitions, Warn for recoverable integration failures, and Error for safety fallback or failed hardware actions.
- Tests commonly use `io.Discard` handlers or a captured buffer (`internal/reporting/reporting_test.go`, `internal/control/statsd_test.go`).

## Comments

**When to Comment:**
- Explain safety invariants, protocol details, hardware quirks, serialization behavior, and non-obvious concurrency (`internal/model/config.go`, `internal/mqtt/client_test.go`).
- Keep comments close to the relevant field or algorithm; avoid narrating straightforward Go.

**JSDoc/TSDoc:**
- Not applicable. Exported Go packages, types, and functions use standard Go doc comments where explanation is needed (`internal/execx/execx.go`).

## Function Design

**Size:** Keep parsing, validation, I/O, and orchestration separated. Larger control-loop functions are acceptable when they represent one poll/decision/apply lifecycle (`internal/control/control.go`).

**Parameters:** Pass `context.Context` first for cancellable I/O; inject interfaces/config/logger instead of using global integration state (`internal/webui/server.go`, `internal/mqtt/client.go`).

**Return Values:** Return `(value, error)` for fallible operations and `(value, bool)` for optional state (`internal/state/state.go`). Return typed reports/snapshots where callers need structured results.

## Module Design

**Exports:** Export only package APIs needed by neighboring packages; keep parsing and implementation helpers private (`internal/webui/forms.go`, `internal/model/policy.go`).

**Barrel Files:** Not used. Import the owning package directly.

---

*Convention analysis: 2026-12-11*
