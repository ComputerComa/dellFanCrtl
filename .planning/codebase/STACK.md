---
last_mapped_commit: 1bf7b33118d02afb1752fefffd034091ebdcdca8
last_mapped_at: 2026-12-11
---
# Technology Stack

**Analysis Date:** 2026-12-11

## Languages

**Primary:**
- Go 1.24.4 - daemon, CLI, hardware discovery, control loop, web UI, telemetry, and integrations in `cmd/` and `internal/`.

**Secondary:**
- POSIX shell - installer and command hooks in `install.sh` and `internal/control/control.go`.
- YAML - policy/configuration and deployment manifests in `config.example.yaml` and `deploy/`.
- HTML/CSS - embedded operator UI templates and styling in `internal/webui/templates/` and `internal/webui/static/style.css`.
- Python - vendored TrueNAS app helper templates under `deploy/truenas/catalog/.../templates/library/`.

## Runtime

**Environment:**
- Linux amd64 - target runtime for Dell PowerEdge/iDRAC systems.
- Go runtime is statically compiled with `CGO_ENABLED=0`; production uses the native binary or Debian Bookworm container.

**Package Manager:**
- Go modules (`go mod`) - `go.mod` / `go.sum`.
- Lockfile: `go.sum` present.

## Frameworks

**Core:**
- Go standard library - CLI, HTTP server, embedded assets, subprocesses, TCP/UDP protocols, concurrency, and logging.
- `gopkg.in/yaml.v3` v3.0.1 - YAML policy and inventory serialization in `internal/model/` and `internal/inventory/`.

**Testing:**
- Go `testing` package - unit and integration-style tests co-located throughout `internal/` and `cmd/dellfanctl/`.

**Build/Dev:**
- `go build`, `go vet`, and `go test` - local and CI verification.
- Docker multi-stage build - static amd64 image in `Dockerfile`.
- GitHub Actions - release build, checksum, GitHub Release, and GHCR publication in `.github/workflows/release.yml`.
- systemd - native service deployment described by `deploy/dellfanctl.service.example`.

## Key Dependencies

**Critical:**
- `gopkg.in/yaml.v3` v3.0.1 - configuration, policy, and inventory YAML parsing.
- `ipmitool` - external executable for IPMI sensor reads and Dell OEM iDRAC fan commands, invoked through `internal/ipmi/`.
- `smartmontools` (`smartctl`) - external executable for disk discovery and temperature reads, invoked through `internal/smart/`.

**Infrastructure:**
- No web framework, ORM, MQTT library, Zabbix library, or Prometheus library; protocol clients are implemented with the Go standard library in `internal/mqtt/`, `internal/zabbix/`, `internal/prometheus/`, and `internal/statsd/`.

## Configuration

**Environment:**
- YAML policy loaded from a CLI-selected path, normally `/etc/dellfanctl/config.yaml`; example schema is `config.example.yaml`.
- Optional command-hook environment is supplied at runtime: `DELLFANCTL_EVENT`, `DELLFANCTL_REASON`, `DELLFANCTL_NODE`, and `DELLFANCTL_TIME` (`internal/model/config.go`).
- Secrets are configuration fields such as `webui.auth_token` and `mqtt.password`; `.env` configuration is not used.

**Build:**
- `go.mod`, `go.sum`, `Dockerfile`, and `.github/workflows/release.yml`.
- Version is injected through `-ldflags` into `internal/version.Version`.
- Web assets are compiled into the binary with `go:embed` in `internal/webui/server.go`.

## Platform Requirements

**Development:**
- Go 1.24.4, Linux tooling, and tests; hardware-dependent runs additionally require `ipmitool` and `smartctl`.

**Production:**
- Linux amd64 host with IPMI access and `ipmitool`/`smartctl`, or privileged Debian-based container/TrueNAS deployment from `deploy/truenas/`.
- Native installation expects root privileges for hardware access, `/etc` service/config paths, and systemd where service management is used.

---

*Stack analysis: 2026-12-11*
