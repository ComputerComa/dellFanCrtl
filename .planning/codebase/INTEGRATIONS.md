---
last_mapped_commit: 1bf7b33118d02afb1752fefffd034091ebdcdca8
last_mapped_at: 2026-12-11
---
# External Integrations

**Analysis Date:** 2026-12-11

## APIs & External Services

**Dell hardware / IPMI:**
- `ipmitool` - discovers IPMI sensors and issues Dell PowerEdge OEM raw commands to switch iDRAC manual/automatic fan control (`internal/ipmi/ipmi.go`, `internal/control/control.go`).
  - SDK/Client: subprocess wrapper `internal/execx/`.
  - Auth: host IPMI privileges; no application credential.

**Disk hardware / SMART:**
- `smartctl` - scans disks and reads JSON temperature/identity data (`internal/smart/smart.go`).
  - SDK/Client: subprocess wrapper `internal/execx/`.
  - Auth: host device access; no application credential.

**MQTT / Home Assistant:**
- MQTT broker - publishes sensor state, fan PWM, mode, safety flags, availability, and retained Home Assistant discovery configuration (`internal/reporting/mqtt.go`, `internal/mqtt/client.go`).
  - SDK/Client: native MQTT 3.1.1 TCP client; QoS 0/1, reconnect/backoff, keepalive, last will.
  - Auth: `mqtt.username` and `mqtt.password`; broker/port are `mqtt.broker` and `mqtt.port`.

**Zabbix:**
- Zabbix server or proxy - sends trapper values and low-level discovery data (`internal/reporting/zabbix.go`, `internal/zabbix/client.go`).
  - SDK/Client: native Zabbix sender protocol over TCP, default port 10051.
  - Auth: none in the sender protocol; target host identity is `zabbix.host`.

**Operator notification hooks:**
- Arbitrary local shell command, optionally used for fallback/recovery/pending-inventory notifications (`internal/control/control.go`, `config.example.yaml`).
  - SDK/Client: `/bin/sh -c`.
  - Auth: command-specific environment/configuration; examples include ntfy/webhook commands but no built-in HTTP client.

## Data Storage

**Databases:**
- None detected. State is held in memory and persisted as YAML/JSON files.

**File Storage:**
- Local filesystem only: policy YAML, approved inventory YAML, and status JSON; paths are resolved by `internal/model/` and `internal/app/app.go`.
- systemd logs to `/var/log/dellfanctl/` with rotation configured by `deploy/dellfanctl.logrotate`.

**Caching:**
- None external. In-memory latest state snapshot and buffered asynchronous reporting queues are used in `internal/state/` and reporting sinks.

## Authentication & Identity

**Auth Provider:**
- Custom bearer-token protection for the built-in web UI (`internal/webui/server.go`).
  - Implementation: `Authorization: Bearer <token>` or `?token=` compared to `webui.auth_token`; UI defaults to loopback binding.
- MQTT broker authentication is optional username/password configured in `internal/model/policy.go`.
- Zabbix uses configured host name matching (`zabbix.host`), not an auth provider.

## Monitoring & Observability

**Error Tracking:**
- None detected.

**Logs:**
- Structured `log/slog` logging to process stderr/stdout; systemd deployment appends logs to `/var/log/dellfanctl/dellfanctl.log`.
- Optional local StatsD/Netdata gauges via UDP (`internal/statsd/statsd.go`), default documented endpoint `127.0.0.1:8125`.
- Optional Prometheus scrape endpoint at `GET /metrics` (`internal/prometheus/exporter.go`).
- Optional MQTT and Zabbix reporting sinks expose control-loop telemetry and fault state.

## CI/CD & Deployment

**Hosting:**
- GitHub Releases publish a static `linux/amd64` binary and SHA-256 checksum (`.github/workflows/release.yml`).
- GitHub Container Registry publishes `ghcr.io/computercoma/dellfanctl` for tagged releases and `latest`.
- Native Linux/systemd and privileged TrueNAS SCALE/Docker deployment are documented in `deploy/`.

**CI Pipeline:**
- GitHub Actions runs `go vet ./...` and `go test ./...`, builds/checksums the binary, creates the release, then builds and pushes the container (`.github/workflows/release.yml`).

## Environment Configuration

**Required env vars:**
- No process environment variables are required for normal operation.
- GitHub Actions uses `GITHUB_TOKEN` for release/package publication (`.github/workflows/release.yml`).
- Hook commands receive `DELLFANCTL_EVENT`, `DELLFANCTL_REASON`, `DELLFANCTL_NODE`, and `DELLFANCTL_TIME`.

**Secrets location:**
- Operator secrets are supplied in YAML policy fields, notably `webui.auth_token` and `mqtt.password`; secret files are not part of the application integration model.
- CI publication credentials are GitHub Actions-managed `GITHUB_TOKEN`.

## Webhooks & Callbacks

**Incoming:**
- Built-in HTTP UI/API routes for state, policy, group/reporting edits, inventory approval, and rescans (`internal/webui/server.go`); no third-party webhook receiver.
- Prometheus scrapes `GET /metrics`; it is pull-based rather than a callback.

**Outgoing:**
- MQTT publishes state and Home Assistant discovery topics.
- Zabbix sends trapper and discovery packets over TCP.
- StatsD sends UDP gauges.
- Configured shell hooks can call arbitrary notification services/webhooks.

---

*Integration audit: 2026-12-11*
