---
last_mapped_commit: 1bf7b33118d02afb1752fefffd034091ebdcdca8
last_mapped_at: 2026-12-11
---
# Codebase Concerns

**Analysis Date:** 2026-12-11

## Tech Debt

**Large, highly coupled control loop:**
- Issue: The polling, gate evaluation, sensor smoothing, safety fallback, telemetry publication, status-file persistence, and hook execution are concentrated in `Controller` methods in `internal/control/control.go` (approximately 29kB).
- Files: `internal/control/control.go`
- Impact: Changes to safety behavior are difficult to isolate and reason about; regressions can affect fan control and all reporting sinks simultaneously.
- Fix approach: Extract gate state, sensor evaluation, command application, and reporting into independently testable components while retaining one orchestration loop.

**Duplicated deployment/runtime configuration:**
- Issue: The installer, systemd example, Docker/TrueNAS catalog, and application defaults each encode operational assumptions independently.
- Files: `install.sh`, `deploy/dellfanctl.service.example`, `deploy/truenas/docker-compose.yaml`, `deploy/truenas/catalog/trains/community/dellfanctl/1.0.0/`, `internal/model/io.go`
- Impact: A release can install with defaults or permissions that differ from container/catalog deployments.
- Fix approach: Generate deployment artifacts from one versioned source of truth and add consistency checks for image, binary, config path, and version.

**Hand-rolled MQTT protocol implementation:**
- Issue: `internal/mqtt/client.go` implements framing, keepalive, QoS acknowledgement handling, and reconnect-facing state instead of using a maintained MQTT library.
- Files: `internal/mqtt/client.go`
- Impact: Protocol edge cases and broker interoperability bugs are easy to introduce; maintenance burden is high.
- Fix approach: Either adopt a well-tested MQTT 3.1.1/5 client or add packet-level integration tests against multiple broker behaviors.

## Known Bugs

**MQTT PINGRESP is not consumed immediately:**
- Symptoms: The keepalive loop sends PINGREQ and explicitly leaves PINGRESP unread; subsequent QoS acknowledgement reads may encounter the queued PINGRESP before PUBACK.
- Files: `internal/mqtt/client.go:163-179`, `internal/mqtt/client.go` QoS publish/ack handling
- Trigger: A broker returns normal PINGRESP traffic while publishes use QoS 1.
- Workaround: Use QoS 0 or avoid keepalive with QoS 1 until packet dispatch is corrected.

**Custom groups can retain stale sensor IDs:**
- Symptoms: Discovery merge deliberately carries custom groups unchanged, including IDs that no longer exist.
- Files: `internal/discover/discover.go:169-197`, `internal/model/config.go:132-153`
- Trigger: Hardware removal or re-discovery after a custom group references a removed sensor.
- Workaround: Review the merge report and run a dry-run before enabling control.

## Security Considerations

**Web UI has no CSRF protection:**
- Risk: A browser with an authenticated session/token can be induced to submit state-changing form requests from another origin; inventory approval and fan-policy edits are privileged operations.
- Files: `internal/webui/server.go:127-141`, `internal/webui/server.go:370-433`
- Current mitigation: Loopback is the default and optional bearer authentication exists.
- Recommendations: Add CSRF tokens and Origin/Referer validation for browser forms; avoid accepting bearer tokens in query strings.

**Bearer token accepted in URL query parameters:**
- Risk: `?token=` can be recorded in browser history, proxy logs, access logs, and referrers.
- Files: `internal/webui/server.go:188-203`, `internal/model/policy.go:33-38`
- Current mitigation: Authorization header is supported and loopback is the default.
- Recommendations: Remove query-token support or make it an explicit compatibility option with warnings.

**Prometheus defaults to a non-loopback listener:**
- Risk: Metrics are exposed on `0.0.0.0:9836` without authentication or TLS, potentially revealing hardware, temperatures, and operational state to any reachable network client.
- Files: `internal/model/io.go:40-46`, `internal/prometheus/exporter.go:24-49`
- Current mitigation: Only `/metrics` is exposed and deployment firewalls may restrict access.
- Recommendations: Default to loopback, document firewall requirements, or support network-level authentication/TLS.

**Shell hooks execute configured commands:**
- Risk: `on_fallback_cmd` and `on_recover_cmd` are executed through `/bin/sh -c`; a compromised or writable policy file becomes arbitrary daemon-user command execution.
- Files: `internal/control/control.go:35-37`, `internal/control/control.go:700-740`, `internal/model/policy.go`
- Current mitigation: Config files are written with owner-only permissions by model I/O.
- Recommendations: Prefer argv-based hooks or a constrained executable allowlist, validate ownership/permissions before loading policy, and document the trust boundary.

## Performance Bottlenecks

**Full hardware probing can block operational transitions:**
- Problem: IPMI/SMART discovery is an external-command-heavy operation and is used by gate evaluation/rescan paths.
- Files: `internal/discover/probe.go`, `internal/ipmi/ipmi.go`, `internal/smart/smart.go`, `internal/execx/execx.go`
- Cause: A full SDR walk or slow/spun-down disk can take seconds per command, with the documented per-command timeout reaching 10 seconds.
- Improvement path: Cache probe results with an explicit freshness bound, parallelize independent SMART probes with bounded concurrency, and expose probe progress/status separately from the control tick.

**Unbounded telemetry label cardinality:**
- Problem: Prometheus output is generated from every gauge and its labels on each tick.
- Files: `internal/prometheus/exporter.go:52-70`, `internal/control/control.go`
- Cause: Sensor names/IDs and discovered hardware can become labels; inventory growth creates more time-series and larger snapshots.
- Improvement path: Enforce a fixed label schema and cardinality limits, reject or aggregate dynamic labels, and cap serialized snapshot size.

## Fragile Areas

**Fan safety and fallback state machine:**
- Files: `internal/control/control.go`, `internal/ipmi/ipmi.go`, `internal/state/state.go`
- Why fragile: Safety decisions combine stale readings, required sensors, gate status, threshold checks, ramp/hold counters, and external iDRAC commands; a small ordering change can leave manual mode active or cause excessive command churn.
- Safe modification: Preserve fail-closed behavior, add table-driven tests for every transition and cancellation path, and test command failure after each mode change.
- Test coverage: `internal/control/control_test.go` is substantial, but real `ipmitool`/BMC behavior and concurrent hook shutdown are not integration-tested.

**Web UI policy mutation:**
- Files: `internal/webui/server.go`, `internal/webui/forms.go`, `internal/webui/server_test.go`
- Why fragile: Handlers clone and mutate a whole policy, then persist it; concurrent browser requests and daemon reloads can overwrite unrelated settings.
- Safe modification: Add optimistic versioning or serialized transactional updates, validate the complete policy before save, and test concurrent PUT/form requests.
- Test coverage: Request-level tests cover common happy paths; CSRF, size limits, malformed-but-valid large JSON, and concurrent writes are not covered.

**External command parsing:**
- Files: `internal/ipmi/ipmi.go`, `internal/smart/smart.go`, `internal/discover/probe.go`
- Why fragile: Vendor firmware output and locale/format variations are parsed from command text; missing or changed fields can silently produce incomplete readings.
- Safe modification: Keep parsers pure, preserve raw command fixtures from multiple Dell generations, and fail closed when required fields are ambiguous.
- Test coverage: `internal/ipmi` and `internal/smart` have no package tests.

## Scaling Limits

**Single-process polling model:**
- Current capacity: One controller loop processes all configured sensors/groups sequentially each poll.
- Limit: Large drive/sensor inventories and slow external probes consume the poll interval and can delay fallback/reporting.
- Scaling path: Separate discovery from regular reads, bound concurrency, and instrument tick duration versus configured poll interval.

**Status/config file writes:**
- Current capacity: A single local JSON snapshot/policy file is used for operator visibility and persistence.
- Limit: Filesystem latency or a full/read-only filesystem can make status updates fail; consumers have no durable event history.
- Scaling path: Make writes atomic with fsync/error metrics, rate-limit unchanged snapshots, and optionally expose an in-memory/API history.

## Dependencies at Risk

**Go toolchain requirement:**
- Risk: `go.mod` requires Go `1.24.4`, which may not be available in older host distributions targeted by the installer and TrueNAS deployments.
- Impact: Source builds fail unless the exact newer toolchain is installed.
- Migration plan: Document the minimum toolchain in every deployment path, test supported host versions, and avoid raising the go directive without a release compatibility decision.

## Missing Critical Features

**Transport security for remote reporting/UI:**
- Problem: MQTT is plain TCP by default and the web UI/Prometheus exporter have no TLS support.
- Blocks: Safe deployment on untrusted networks without an external reverse proxy or VPN.

## Test Coverage Gaps

**Hardware command and parser integration:**
- What's not tested: Realistic `ipmitool` and `smartctl` failures, timeouts, locale/vendor output, and BMC command semantics.
- Files: `internal/ipmi/ipmi.go`, `internal/smart/smart.go`, `internal/discover/probe.go`
- Risk: A firmware/output change can produce unsafe or incomplete control inputs unnoticed.
- Priority: High

**Security and concurrent HTTP behavior:**
- What's not tested: CSRF, query-token leakage, oversized bodies, concurrent policy saves, and authorization on every mutating route.
- Files: `internal/webui/server.go`, `internal/webui/server_test.go`
- Risk: Privileged configuration or inventory actions may be triggered unexpectedly or lost under concurrent edits.
- Priority: High

**Deployment artifact verification:**
- What's not tested: Installer checksum/version paths, systemd hardening, Docker/TrueNAS rendered configuration, and upgrades from older config formats.
- Files: `install.sh`, `cmd/dellfanctl/install_service.go`, `deploy/truenas/`, `cmd/dellfanctl/migrate_cmd.go`
- Risk: Release installation succeeds while runtime permissions, paths, or service behavior are incorrect.
- Priority: Medium

---

*Concerns audit: 2026-12-11*
