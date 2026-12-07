# BRIEF: fan RPM as a labelled metric family

## Why
`internal/control/telemetry.go` currently emits one metric **name** per fan:
`dellfanctl_fan_fan1_rpm`, `...fan2_rpm`, ... This is a Prometheus
anti-pattern and it actively breaks downstream consumers:

- OpenObserve's PromQL layer rejects `{__name__=~"dellfanctl_fan_fan._rpm"}`
  with `400 "metric name is required"` (name regex unsupported).
- `or`-unions across the 6 metric names silently collapse to 1 series
  (binary ops strip `__name__`).
- Result: dashboards/alerts need a `sum by (fan)(label_replace(...)) or ...`
  six-way hack, and every future consumer repeats it.

The fix is in dellfanctl itself: carry series identity in **labels**, not in
the metric name.

## Scope (files)

1. `internal/telemetry/gauge.go`
   - Add `Labels map[string]string` to `Gauge`.

2. `internal/prometheus/exporter.go`
   - Render labels: `dellfanctl_fan_rpm{fan="fan1"} 5280.00`
   - `# TYPE` line still printed once per metric name (dedupe by name, not
     by name — the `seen` map keys must remain the metric name).
   - Label output must be deterministic: sort label keys.
   - Sanitize per Prometheus text format: keys `[a-zA-Z_][a-zA-Z0-9_]*`;
     escape `\\`, `\"`, `\n` in values.

3. `internal/control/telemetry.go`
   - Fan case emits: `Name: "fan_rpm"`, `Labels: {"fan": <sanitized sensor name>}`
     (reuse the existing sanitize+trim pipeline for the value).
   - **Dual-emit transition**: ALSO emit the legacy name
     `fan_<name>_rpm` with no labels, from the same value, so live alert rules
     and dashboards keep working during rollout. Guard this behind a config
     flag `compat.legacy_fan_names` (bool, default **true**); flip default to
     false in a follow-up release once consumers are migrated.
   - Temperature summary metrics stay as-is (they are aggregates, not
     per-sensor identity in the name).

4. `internal/statsd/statsd.go`
   - StatsD has no labels: flatten via `Gauge.StatdName()`-style helper so
     the UDP path keeps emitting `..._fan_fan1_rpm` (same leaf names as
     today — NO behavior change on the statsd wire).

5. Tests
   - `internal/prometheus/exporter_test.go`: extend to assert labelled
     rendering + key sorting + escaping, and that dual-emit produces both
     families in one tick.
   - `internal/control/telemetry_test.go` (or alongside existing control
     tests): assert fan gauge labels and legacy compat flag behavior.
   - Follow the style of existing tests (table-free, exact-string scrape
     assertions are fine here).

## Non-goals / out of scope
- No changes to control loop, curves, discovery, or config schema beyond the
  `compat.legacy_fan_names` flag.
- No OTel/collector or OpenObserve-side changes (the caller handles those).
- Do not remove the legacy names in this PR.

## Acceptance gates
- `go build ./...` and `go test ./...` pass.
- A scrape with the flag=true contains BOTH
  `dellfanctl_fan_rpm{fan="fan1"} ...` and `dellfanctl_fan_fan1_rpm ...`
  per fan.
- With flag=false, only the labelled family appears.
- StatsD wire output byte-identical to current behavior.
- Deployed configs survive: flag absent ⇒ default true (no config rewrite
  needed on existing hosts).
