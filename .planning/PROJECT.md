# dellfanctl (Rust port)

## What This Is

A Rust port of `dellfanctl`, a daemon that replaces the iDRAC's automatic fan curve on Dell PowerEdge hardware. It discovers and classifies IPMI + SMART sensors and drives fan speed by talking directly to the iDRAC's manual fan control interface via `ipmitool raw`, while keeping the iDRAC's own algorithm as a safety net. It is for operators of headless PowerEdge / NAS machines who want quieter, better-informed fan control without surrendering hardware safety.

This project replaces the existing Go 1.24.4 implementation with a behaviorally equivalent Rust one, and reworks the network security posture of the built-in web UI.

## Core Value

**The daemon never takes over the fans on trust.** Manual fan control is only ever entered while a fresh hardware probe matches an inventory an operator explicitly approved; any drift, unreadable sensor, critical threshold, or dangerously low fan RPM hands control straight back to the iDRAC. If everything else in this port fails, this property must not.

## Requirements

### Validated

Inherited from the Go daemon and must survive the port:

- ✓ Discovers and classifies IPMI + SMART sensors (cpu, inlet, exhaust, board, disk, fan_rpm), including disks behind PERC/MegaRAID controllers — existing
- ✓ Operator-approved inventory gate; any hardware drift hands control back to the iDRAC and reports the pending change — existing
- ✓ Per-sensor EMA smoothing, group aggregation (avg/max), curve lookup, max-across-groups, ramp-up/ramp-down limits, ramp-down hold — existing
- ✓ Safety fallback to iDRAC automatic on critical threshold, low fan RPM, or unreliable sensor reads, with `recover_good_ticks` hysteresis — existing
- ✓ Returns the iDRAC to automatic mode on clean shutdown — existing
- ✓ CLI: `discover`, `inventory approve`, `run`, `status`, `revert`, `set-speed`, `migrate`, `install-service` — existing
- ✓ Embedded web UI: hardware/readings viewer, inventory approval, group and curve editing — existing
- ✓ Deployment: systemd unit, Docker image, TrueNAS app catalog, `install.sh`, GitHub Actions release with checksums — existing

### Active

Rust port scope:

- [ ] Rust daemon reproduces discovery, inventory gate, control loop, and safety fallback behavior of the Go daemon
- [ ] CLI verbs, flags, and exit behavior match the Go daemon
- [ ] Existing `config.yaml` and inventory files load unchanged at cutover
- [ ] Exporter config blocks (`mqtt`, `zabbix`, `prometheus`, `statsd`) parse and emit a startup warning rather than failing
- [ ] Web UI preserves the readings viewer, inventory approval, and group/curve editing
- [ ] Web UI binds `127.0.0.1` by default
- [ ] A non-loopback bind without TLS + username + password configured makes the daemon refuse to start
- [ ] TLS supports self-signed certificates, both operator-supplied and auto-generated
- [ ] Web UI authentication is username/password with a session cookie
- [ ] Bearer token auth and the `?token=` query parameter are removed
- [ ] The HTTP API is unreachable except through an authenticated web UI session
- [ ] State-changing requests carry CSRF protection and Origin/Referer validation
- [ ] Static `linux/amd64` binary; systemd unit, Docker image, TrueNAS catalog entry, `install.sh`, and release workflow ported

### Out of Scope

- **Telemetry exporters in v1** — MQTT, Zabbix, Prometheus, StatsD, and Home Assistant discovery are not ported. They exist and work in the Go daemon; they return in a follow-on milestone as configurable drop-ins.
- **External / programmatic API access** — the HTTP API is UI-only by design. No API keys, no scripting surface.
- **Bearer token and `?token=` authentication** — dropped outright, not deprecated.
- **`ipmitool` / `smartctl` test harness** — declined. The hardware-facing path is validated manually.
- **MQTT protocol-version decision (3.1.1 vs 5) and QoS scope** — moot in v1. When exporters land, `rumqttc` covers both versions.
- **Refactoring beyond behavioral parity** — the port targets parity, not restructuring.

## Context

**The existing system.** A Go 1.24.4 daemon: 7,263 lines of production code across 31 files and 20 packages, plus 3,011 lines of tests across 19 files and 68 non-Go assets. One `go:embed` for the web UI's templates and static files. A single static `linux/amd64` binary built with `CGO_ENABLED=0`. It shells out to `ipmitool` and `smartctl`; the only third-party dependency is `gopkg.in/yaml.v3`. The MQTT, Zabbix, Prometheus and StatsD clients are all hand-rolled on the standard library.

**Why Rust.** The trigger was maintenance burden: `internal/mqtt/client.go` hand-rolls MQTT framing, keepalive, connect, QoS acknowledgement and packet parsing, and the map flags a latent PINGRESP/QoS-1 ordering bug. The deeper blocker is that **no Go MQTT client speaks both MQTT 3.1.1 and 5** — `paho.mqtt.golang` is 3.1.1-only, `paho.golang` is v5-only, and HiveMQ's dual-protocol client is Java-only (verified: `hivemq-mqtt-client-go` 404s on both GitHub and pkg.go.dev). Rust's `rumqttc` covers both. A smaller static binary and a lower runtime footprint on headless NAS hardware are the secondary motivations.

**Why not .NET 10.** Viable, but a self-contained publish lands around 60–80 MB against a Go binary an order of magnitude smaller, with a higher baseline RSS — a poor trade for an appliance daemon, and it bloats the TrueNAS catalog image.

**Deployment reality.** These are headless PowerEdge / NAS boxes. Operators must be able to edit fan curves without an SSH port-forward, which is why the UI has historically been reachable off-loopback — and why the security model is being reworked rather than simply locked down.

**Known issues in the Go original, carried forward or explicitly deferred.** `internal/control/control.go` is a 1,003-line highly coupled safety state machine; `internal/ipmi` and `internal/smart` have no package tests and no integration coverage against real BMC behavior; the web UI has no CSRF protection; `?token=` leaks into history, proxy logs and referrers; Prometheus defaults to `0.0.0.0:9836` without auth; deployment defaults are duplicated across `install.sh`, the systemd example, the Docker/TrueNAS catalog, and application defaults.

## Constraints

- **Tech stack**: Rust — replaces Go 1.24.4. No Go code ships in the ported daemon.
- **Platform**: `linux/amd64`, statically linked; target hosts are Dell PowerEdge systems with IPMI access.
- **Runtime dependencies**: external `ipmitool` and `smartctl` binaries, plus root (or an equivalent non-root setup) for `/dev/ipmi0` and the storage controller.
- **Safety**: fail-closed gate and fallback semantics must be preserved exactly. This port changes language and network posture, not fan-control behavior.
- **Network**: the UI must stay reachable on headless hosts without SSH tunneling, but must never be exposed unauthenticated off-loopback.
- **Compatibility**: existing `config.yaml` and inventory files must load at cutover; no operator should have to rewrite config to upgrade.
- **Testing**: no hardware test harness. `ipmitool`/`smartctl`-dependent paths are validated manually against real hardware.

## Key Decisions

| Decision | Rationale | Outcome |
|----------|-----------|---------|
| Port to Rust | Maintenance burden of hand-rolled protocol code; no Go MQTT client covers both 3.1.1 and 5; smaller static binary and lower footprint | — Pending |
| Reject .NET 10 | Self-contained artifact ~60–80 MB and higher baseline RSS are a poor fit for a NAS appliance daemon | — Pending |
| Maximum feature parity, minus exporters | Preserves operator workflows and config compatibility at cutover while keeping v1 tractable | — Pending |
| Exclude all telemetry exporters from v1 | MQTT, Zabbix, Prometheus, StatsD and HA discovery deferred; they exist and work in the Go daemon | — Pending |
| Exporters become configurable drop-ins later | End goal is a plugin-style telemetry layer rather than hardcoded sinks | — Pending |
| Web UI defaults to `127.0.0.1` | Safe out of the box; explicit opt-in to expose | — Pending |
| Non-loopback bind fails closed without TLS + username + password | Lets headless operators skip the SSH tunnel while never silently exposing an unauthenticated privileged UI | — Pending |
| TLS must support self-signed certificates | Home and lab brokers/hosts rarely have CA-issued certs; both operator-supplied and auto-generated paths supported | — Pending |
| Username/password session auth replaces bearer token | Token-in-URL leaks into history, proxy logs and referrers; the no-tunnel workflow pushed people toward the leakiest path | — Pending |
| `?token=` and bearer auth dropped, not deprecated | No compatibility path for an auth mechanism being removed for security reasons | — Pending |
| HTTP API reachable only through the web UI | Deliberately removes the programmatic attack surface; the UI is the only client | — Pending |
| Exporter config blocks tolerated with a startup warning | Keeps existing `config.yaml` files working at cutover without pretending the exporters exist | — Pending |
| No `ipmitool`/`smartctl` test harness | Declined by the operator; accepted that the safety-critical hardware path has no automated verification | ⚠️ Revisit |

## Evolution

This document evolves at phase transitions and milestone boundaries.

**After each phase transition** (via `$gsd-transition`):
1. Requirements invalidated? → Move to Out of Scope with reason
2. Requirements validated? → Move to Validated with phase reference
3. New requirements emerged? → Add to Active
4. Decisions to log? → Add to Key Decisions
5. "What This Is" still accurate? → Update if drifted

**After each milestone** (via `$gsd-complete-milestone`):
1. Full review of all sections
2. Core Value check — still the right priority?
3. Audit Out of Scope — reasons still valid?
4. Update Context with current state

---
*Last updated: 2026-12-11 after initialization*
