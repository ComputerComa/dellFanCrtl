---
last_mapped_commit: 1bf7b33118d02afb1752fefffd034091ebdcdca8
last_mapped_at: 2026-12-11
---
<!-- refreshed: 2026-12-11 -->
# Architecture

**Analysis Date:** 2026-12-11

## System Overview

```text
┌─────────────────────────────────────────────────────────────┐
│ CLI / service entry point                                   │
│ `cmd/dellfanctl/main.go`                                    │
│ discover, inventory, run, status, revert, set-speed, web UI │
└──────────────────────────┬──────────────────────────────────┘
                           ▼
┌─────────────────────────────────────────────────────────────┐
│ Application orchestration                                   │
│ `internal/app/app.go`                                       │
│ config, inventory gate, controller, sinks, HTTP backend     │
└───────────────┬─────────────────────┬───────────────────────┘
                ▼                     ▼
┌────────────────────────┐  ┌────────────────────────────────┐
│ Discovery / policy      │  │ Control loop                   │
│ `internal/discover`     │  │ `internal/control`             │
│ `inventory`, `model`    │  │ curve, IPMI, SMART, state      │
└──────────────┬─────────┘  └───────────────┬────────────────┘
               ▼                           ▼
┌─────────────────────────────────────────────────────────────┐
│ Hardware and external outputs                               │
│ `internal/ipmi`, `internal/smart`, `internal/reporting`,    │
│ `internal/prometheus`, `internal/statsd`, `internal/webui`  │
└─────────────────────────────────────────────────────────────┘
```

## Component Responsibilities

| Component | Responsibility | File |
|-----------|----------------|------|
| CLI | Selects commands, parses flags, manages signals | `cmd/dellfanctl/main.go` |
| Application | Wires policy, inventory, gate, loop, sinks, and UI | `internal/app/app.go` |
| Model | YAML policy/config and domain types | `internal/model/config.go`, `internal/model/io.go` |
| Discovery | Probes and classifies IPMI/SMART hardware | `internal/discover/discover.go`, `internal/discover/probe.go` |
| Inventory | Persists approved hardware and computes drift | `internal/inventory/inventory.go` |
| Controller | Polls, smooths, aggregates, curves, safety-falls back, and commands iDRAC | `internal/control/control.go` |
| Shared state | Publishes one consistent snapshot to readers | `internal/state/state.go` |
| Reporting | Asynchronous MQTT/Zabbix sinks | `internal/reporting/reporting.go`, `internal/reporting/mqtt.go`, `internal/reporting/zabbix.go` |
| Web UI | Embedded HTML/API operator interface | `internal/webui/server.go`, `internal/webui/templates/` |

## Pattern Overview

**Overall:** Layered Go daemon with an orchestration facade, interface-driven hardware/output adapters, and a safety-gated polling state machine.

**Key Characteristics:**
- `internal/model` is dependency-light and is the shared domain/config contract.
- `internal/app.App` is the composition root and implements both the control `Gate` and web UI `Backend` interfaces.
- The controller fails closed: only `state.GateStatus.OK` permits manual fan control.
- One `state.Snapshot` is shared with the web UI, status JSON, metrics, and reporting sinks.
- Hardware commands are isolated behind `internal/ipmi` and external process helpers in `internal/execx`.

## Layers

**CLI layer:**
- Purpose: User-facing commands and process lifecycle.
- Location: `cmd/dellfanctl/`
- Contains: command handlers and flag parsing.
- Depends on: application, model, IPMI, inventory.
- Used by: compiled `dellfanctl` binary and systemd service.

**Orchestration layer:**
- Purpose: Assemble runtime dependencies and coordinate approval/config changes.
- Location: `internal/app/app.go`
- Contains: `App`, gate evaluation, sink construction, web backend methods.
- Depends on: model, discover, inventory, control, reporting, state, webui.
- Used by: CLI run command and HTTP UI.

**Domain and persistence layer:**
- Purpose: Represent policy, sensors, groups, inventory, and snapshots; load/save YAML and JSON.
- Location: `internal/model/`, `internal/inventory/`, `internal/state/`
- Contains: typed structs, validation, atomic writes, drift/approval, synchronized store.
- Depends on: standard library and YAML library.
- Used by: every runtime layer.

**Control and hardware layer:**
- Purpose: Discover readings and safely drive fan speed.
- Location: `internal/control/`, `internal/discover/`, `internal/ipmi/`, `internal/smart/`, `internal/curve/`
- Contains: polling loop, smoothing, grouping, safety transitions, subprocess-backed probes/commands.
- Depends on: model and state.
- Used by: `internal/app.App`.

**Presentation/output layer:**
- Purpose: Expose snapshots and publish telemetry.
- Location: `internal/webui/`, `internal/reporting/`, `internal/prometheus/`, `internal/statsd/`
- Contains: HTTP handlers/templates, asynchronous sinks, metrics exporters.
- Depends on: state and model; UI depends on narrow `webui.Backend`.
- Used by: running application.

## Data Flow

### Primary Request Path

1. `cmd/dellfanctl/main.go` loads policy and constructs `app.App` (`cmd/dellfanctl/main.go:121`).
2. `App.Run` performs optional legacy migration, creates sinks, creates `control.Controller`, and starts the web server (`internal/app/app.go:94`).
3. The controller evaluates the gate through `App.Evaluate`; `discover.Probe` reads IPMI/SMART and inventory diff compares the candidate (`internal/app/app.go:140`).
4. On an allowed gate, each controller tick reads sensors, applies EMA/group curves/ramp limits, and sends IPMI commands (`internal/control/control.go:175`).
5. The completed `state.Snapshot` is stored, written to status output, and delivered to metrics/reporting/UI readers.

### Approval Flow

1. CLI `inventory approve` or web POST calls `App.Approve` (`internal/app/app.go:228`).
2. A fresh probe is compared and saved to the resolved inventory path via `inventory.Save`.
3. The controller is invalidated so the next tick re-evaluates immediately.

**State Management:**
- `state.Store` uses an RWMutex and retains the latest snapshot.
- `App` protects configuration/sinks/web with `mu` and probe/gate data with `gateMu`.
- `Controller` serializes ticks and runtime policy changes with `mu`.

## Key Abstractions

**Gate:**
- Purpose: Decide whether manual fan control is safe.
- Examples: `control.Gate`, implemented by `internal/app.App`.
- Pattern: Small interface returning `state.GateStatus`; errors fail closed.

**Sink:**
- Purpose: Consume completed snapshots without blocking the control loop.
- Examples: `internal/reporting/mqtt.go`, `internal/reporting/zabbix.go`.
- Pattern: `Publish`, `Close`, and `Name` interface; implementations buffer asynchronously.

**Web backend:**
- Purpose: Keep HTTP presentation independent from application internals.
- Examples: `webui.Backend`, implemented by `internal/app/app.go`.
- Pattern: Narrow interface exposing snapshots, policy, inventory, gate, rescan, and approval.

## Entry Points

**CLI binary:**
- Location: `cmd/dellfanctl/main.go`
- Triggers: shell invocation or `deploy/dellfanctl.service.example`.
- Responsibilities: dispatch commands, load config, handle signals, invoke app/control operations.

**HTTP server:**
- Location: `internal/webui/server.go`
- Triggers: enabled `web_ui` policy during `App.Run`.
- Responsibilities: render embedded pages and handle policy/inventory APIs.

**Systemd/container deployment:**
- Location: `deploy/dellfanctl.service.example`, `Dockerfile`, `deploy/truenas/`.
- Triggers: systemd or TrueNAS container runtime.
- Responsibilities: package and run the same CLI binary.

## Architectural Constraints

- **Threading:** Main control loop is ticker-driven; web server and reporting publishers run concurrently; subprocess probes/commands use contexts and bounded timeouts.
- **Global state:** Runtime state is held in `App`, `Controller`, and `state.Store`; templates/static assets are package-embedded in `internal/webui/server.go`.
- **Circular imports:** Not detected; `model` remains dependency-light to prevent cycles.
- **Safety gate:** No manual mode without approved inventory, complete discovery, and matching live hardware.
- **Persistence:** Policy and inventory are separate files; policy writes use atomic replacement in `internal/model/io.go`.

## Anti-Patterns

### Bypassing the inventory gate

**What happens:** Calling manual IPMI commands directly outside the guarded controller path can take over fans without approval.
**Why it's wrong:** Hardware drift or incomplete discovery can make manual control unsafe.
**Do this instead:** Route automated operation through `control.Controller` and `control.Gate`; reserve explicit `set-speed` for its confirmed escape-hatch command in `cmd/dellfanctl/main.go`.

### Deriving separate sensor models

**What happens:** A new output independently reconstructs sensor lists instead of consuming the control-loop snapshot.
**Why it's wrong:** UI, metrics, and alerts can disagree about hardware and readings.
**Do this instead:** Consume `state.Snapshot` through `state.Store` or `reporting.Sink`, as done in `internal/reporting/` and `internal/webui/server.go`.

## Error Handling

**Strategy:** Return wrapped errors at boundaries, log non-fatal integration failures, and fail closed for safety decisions.

**Patterns:**
- Contexts bound probe, HTTP shutdown, hooks, and IPMI operations.
- Controller returns iDRAC to automatic mode on safety fallback and normal exit.
- Optional telemetry/UI startup failures are logged while core control continues.
- Configuration is validated before use and writes are atomic.

## Cross-Cutting Concerns

**Logging:** Structured `log/slog` passed from CLI through app/controller and adapters.
**Validation:** `model.Config.Validate` plus YAML decoding; inventory and discovery validate/compare identities.
**Authentication:** Optional bearer token middleware in `internal/webui/server.go`; default bind is loopback.

---

*Architecture analysis: 2026-12-11*
