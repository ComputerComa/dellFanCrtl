---
last_mapped_commit: 1bf7b33118d02afb1752fefffd034091ebdcdca8
last_mapped_at: 2026-12-11
---
# Codebase Structure

**Analysis Date:** 2026-12-11

## Directory Layout

```text
dellFanCrtl/
├── cmd/dellfanctl/             # CLI entry point and command handlers
├── internal/                   # Non-importable application packages
│   ├── app/                    # Runtime composition/orchestration
│   ├── classify/               # Sensor classification
│   ├── control/                # Polling, fan curve and safety loop
│   ├── curve/                  # Curve interpolation
│   ├── discover/               # IPMI/SMART discovery and probing
│   ├── execx/                  # External command execution helper
│   ├── inventory/              # Approved inventory persistence and diff
│   ├── ipmi/                   # iDRAC/IPMI command adapter
│   ├── model/                  # Config and domain types
│   ├── mqtt/                   # MQTT client
│   ├── prometheus/             # Prometheus exporter
│   ├── reporting/              # MQTT/Zabbix snapshot sinks
│   ├── smart/                  # SMART adapter
│   ├── state/                  # Runtime snapshots and gate state
│   ├── statsd/                 # StatsD publisher
│   ├── telemetry/              # Metric/gauge helpers
│   ├── version/                # Build version
│   └── webui/                  # HTTP handlers, embedded templates, CSS
├── deploy/                     # systemd, logrotate, Zabbix, TrueNAS artifacts
├── config.example.yaml         # Example policy configuration
├── Dockerfile                  # Container build
├── install.sh                  # Linux installation script
├── go.mod, go.sum              # Go module metadata
└── README.md                   # Usage and safety documentation
```

## Directory Purposes

**`cmd/dellfanctl/`:**
- Purpose: Stable user-facing command surface.
- Contains: `main.go` and command-specific files such as `inventory_cmd.go`, `status_cmd.go`, `migrate_cmd.go`.
- Key files: `cmd/dellfanctl/main.go`.

**`internal/model/`:**
- Purpose: Shared policy/config schema and serialization.
- Contains: config, validation, YAML I/O, policy types and tests.
- Key files: `internal/model/config.go`, `internal/model/io.go`, `internal/model/policy.go`.

**`internal/control/`:**
- Purpose: Runtime fan-control state machine.
- Contains: controller, gate handling, telemetry/status integration, tests.
- Key files: `internal/control/control.go`, `internal/control/gate_test.go`.

**`internal/discover/`, `internal/inventory/`:**
- Purpose: Hardware probing and explicit operator approval.
- Contains: probe/classification flow, inventory save/load/diff/approval.
- Key files: `internal/discover/discover.go`, `internal/discover/probe.go`, `internal/inventory/inventory.go`.

**`internal/webui/`:**
- Purpose: Operator dashboard and policy/inventory management.
- Contains: Go handlers/forms, embedded HTML templates, static CSS, tests.
- Key files: `internal/webui/server.go`, `internal/webui/forms.go`, `internal/webui/templates/`.

**`deploy/`:**
- Purpose: Runtime packaging and external integration configuration.
- Contains: service example, logrotate, Zabbix template, Docker/TrueNAS catalog.
- Key files: `deploy/dellfanctl.service.example`, `deploy/truenas/docker-compose.yaml`.

## Key File Locations

**Entry Points:**
- `cmd/dellfanctl/main.go`: command dispatcher and process signal handling.
- `internal/app/app.go`: daemon composition root.
- `internal/webui/server.go`: HTTP handler/server entry point.

**Configuration:**
- `config.example.yaml`: reviewable policy example.
- `internal/model/config.go`: schema and validation.
- `internal/model/io.go`: YAML loading and atomic saving.

**Core Logic:**
- `internal/control/control.go`: polling, smoothing, curve application, fallback.
- `internal/discover/probe.go`: live hardware probe.
- `internal/inventory/inventory.go`: approved hardware and drift.
- `internal/ipmi/ipmi.go`: iDRAC control.
- `internal/curve/curve.go`: interpolation.

**Testing:**
- Tests are co-located beside implementations throughout `cmd/dellfanctl/` and `internal/*/`, using `_test.go` names.
- Web UI assets are under `internal/webui/templates/` and `internal/webui/static/`.

## Naming Conventions

**Files:**
- Lowercase Go package/file names with underscores only for test suffixes, e.g. `inventory_cmd.go` and `control_test.go`.
- Deployment/config files use descriptive lowercase names, e.g. `docker-compose.yaml`, `config.example.yaml`.

**Directories:**
- Lowercase package directories under `internal/`; command directory is `cmd/dellfanctl/`.
- Deployment trees mirror target platform/vendor structure under `deploy/truenas/catalog/...`.

## Where to Add New Code

**New Feature:**
- Primary code: add or extend the relevant package under `internal/` (or a new package if it has a distinct boundary).
- CLI command: `cmd/dellfanctl/`, with dispatch added in `cmd/dellfanctl/main.go` and command logic in a focused `*_cmd.go`.
- Tests: co-locate as `*_test.go` beside the implementation.

**New Component/Module:**
- Hardware/process adapter: `internal/ipmi/`, `internal/smart/`, or `internal/execx/`.
- Output integration: `internal/reporting/` implementing `reporting.Sink`.
- UI page/API: `internal/webui/server.go`, `internal/webui/forms.go`, plus `internal/webui/templates/` and `internal/webui/static/`.

**Utilities:**
- Shared domain helpers: `internal/model/` only when they are part of the domain contract.
- Runtime snapshot/state helpers: `internal/state/`.
- Generic algorithm: its focused package, such as `internal/curve/` or `internal/telemetry/`.

## Special Directories

**`internal/webui/templates/` and `internal/webui/static/`:**
- Purpose: Embedded operator UI assets.
- Generated: No.
- Committed: Yes.

**`deploy/truenas/catalog/.../templates/library/`:**
- Purpose: Upstream/packaging Python helper library used by TrueNAS app templates.
- Generated: No.
- Committed: Yes.

**`.planning/codebase/`:**
- Purpose: GSD-generated codebase mapping documents.
- Generated: Yes.
- Committed: Depends on project workflow; produced by mapping agents.

---

*Structure analysis: 2026-12-11*
