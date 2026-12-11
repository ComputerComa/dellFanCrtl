---
last_mapped_commit: 1bf7b33118d02afb1752fefffd034091ebdcdca8
last_mapped_at: 2026-12-11
---
# Testing Patterns

**Analysis Date:** 2026-12-11

## Test Framework

**Runner:**
- Go's standard `testing` package; test files are co-located with implementation.
- No external test runner or test configuration file was detected.

**Assertion Library:**
- Standard `testing.T` methods (`Errorf`, `Fatalf`, `Fatal`, `Error`); no third-party assertion library is used.

**Run Commands:**
```bash
go test ./...                 # Run all package tests
go test ./... -count=1       # Bypass cached results
go vet ./... && go test ./... # CI verification
go test -cover ./...         # Print package coverage summaries
go test -coverprofile=coverage.out ./...
go tool cover -func=coverage.out
```

## Test File Organization

**Location:**
- Tests are co-located in the same package directories, for example `internal/model/config_test.go` and `internal/webui/server_test.go`.
- Packages without tests are reported by Go as `[no test files]`; examples include `internal/app`, `internal/execx`, `internal/ipmi`, `internal/smart`, `internal/telemetry`, and `internal/version`.

**Naming:**
- Files use the implementation name plus `_test.go`.
- Functions use `Test<Subject><Behavior>` (`TestValidateRejectsDuplicateSensorID`, `TestSafetyTripOnFanFailure`).

**Structure:**
```text
internal/<package>/
├── implementation.go
└── implementation_test.go
cmd/dellfanctl/
├── command.go
└── main_test.go
```

## Test Structure

**Suite Organization:**
```go
func TestValidateRejectsUnknownSensorInGroup(t *testing.T) {
    cfg := validConfig()
    cfg.Groups[0].SensorIDs = append(cfg.Groups[0].SensorIDs, "does-not-exist")
    if err := cfg.Validate(); err == nil {
        t.Fatal("expected error for unknown sensor id in group")
    }
}
```

**Patterns:**
- Build reusable valid/default fixtures in package helpers (`validConfig` in `internal/model/config_test.go`, `testConfig` in `internal/control/control_test.go`).
- Prefer focused behavior tests with explicit expected values and failure messages.
- Use `t.Helper()` in test setup helpers and `t.Cleanup()` for server/listener teardown (`internal/webui/server_test.go`, `internal/mqtt/client_test.go`).
- Tests are generally sequential; no `t.Parallel` pattern was detected.
- Table-driven tests are not a dominant repository pattern; use direct tests when each safety or validation scenario has distinct setup.

## Mocking

**Framework:** Hand-written fakes, stubs, local listeners, and temporary executable scripts; no mocking framework is used.

**Patterns:**
```go
type fakeBackend struct {
    snap state.Snapshot
    hasSnap bool
    approveCalls int
}

func (f *fakeBackend) Snapshot() (state.Snapshot, bool) { return f.snap, f.hasSnap }
```

Use narrow interfaces and record calls/results in fakes (`internal/webui/server_test.go`). For protocol integrations, create a local TCP fake that performs the minimal handshake and records messages (`internal/mqtt/client_test.go`). For command execution, write executable shell scripts into `t.TempDir()` (`cmd/dellfanctl/main_test.go`, `internal/control/statsd_test.go`).

**What to Mock:**
- External hardware commands, network brokers/servers, backend interfaces, clocks or state sources where needed to isolate behavior.
- Use `httptest.NewServer`/`httptest.NewRequest` for HTTP handlers (`internal/webui/server_test.go`) and local UDP/TCP endpoints for telemetry/protocol tests.

**What NOT to Mock:**
- Pure validation, curve, classification, state, and aggregation logic; test those directly.
- Standard parsing/serialization behavior unless the package owns meaningful error handling around it.

## Fixtures and Factories

**Test Data:**
```go
func validConfig() Config {
    cfg := Default()
    cfg.Sensors = []Sensor{...}
    cfg.Groups = []Group{...}
    return cfg
}
```

Fixtures are constructed in Go with `model.Default()` and then minimally overridden. Integration tests use realistic protocol payloads and temporary files rather than global fixture directories.

**Location:**
- Fixture helpers live beside the tests that use them (`internal/control/control_test.go`, `internal/model/config_test.go`).
- Temporary files and scripts belong under `t.TempDir()`; do not rely on host `/etc`, hardware, or long-lived services.

## Coverage

**Requirements:** No numeric coverage target or coverage gate was detected. CI requires `go vet ./...` and `go test ./...` (`.github/workflows/release.yml`).

**View Coverage:**
```bash
go test -cover ./...
go test -coverprofile=coverage.out ./...
go tool cover -html=coverage.out
```

## Test Types

**Unit Tests:**
- Most tests exercise pure domain logic, parsing, validation, curve/control behavior, state transitions, and serialization (`internal/curve`, `internal/model`, `internal/control`, `internal/state`).

**Integration Tests:**
- HTTP handler tests use a real `httptest.Server`; MQTT tests use a real local TCP fake broker; exporter/reporting tests use local endpoints or captured logs (`internal/webui/server_test.go`, `internal/mqtt/client_test.go`, `internal/prometheus/exporter_test.go`).
- CLI tests invoke command paths with temporary configs/scripts and verify files, output, or exit behavior (`cmd/dellfanctl/main_test.go`).

**E2E Tests:**
- No browser, hardware, container, or deployed-system E2E framework was detected. Hardware-facing paths are tested through injected fakes and scripts.

## Common Patterns

**Async Testing:**
```go
c.runHookAsync("fallback", cmdline, "sensor X unreadable")
c.hookWG.Wait()
got, err := os.ReadFile(out)
```

Wait on package-provided synchronization before asserting results; use bounded contexts/timeouts for network operations (`internal/control/control_test.go`, `internal/mqtt/client_test.go`).

**Error Testing:**
```go
if _, err := parseCurve("30,abc"); err == nil {
    t.Fatal("a non-numeric fan percent must be rejected")
}
```

Assert errors are present for invalid input and verify successful calls with exact status/value checks. Prefer testing public behavior and safety outcomes rather than private implementation details.

---

*Testing analysis: 2026-12-11*
