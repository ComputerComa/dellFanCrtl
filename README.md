# dellfanctl

A small Go service that discovers the sensors on a Dell PowerEdge NAS
(IPMI + SMART), classifies them, and drives fan speed by talking directly to
the iDRAC's manual fan control interface via `ipmitool raw`. It replaces the
iDRAC's own (often noisy, coarse) automatic curve with one you control,
while keeping the iDRAC as a safety net if things go wrong.

**It never takes over the fans on trust.** Hardware is discovered
automatically, but the daemon only enters manual fan control while a fresh
probe matches an inventory an operator explicitly approved. Anything else -
a new drive, a removed drive, a drive swapped into the same bay with a
different model or serial, a reclassified sensor, or a probe that couldn't
read everything - keeps the iDRAC in automatic mode and reports the pending
change until you approve it.

## Why

The iDRAC's automatic fan curve is usually tuned conservatively (loud) and
doesn't know about drive temperatures behind a RAID/HBA controller, which it
can't see. `dellfanctl` reads both the IPMI sensor table (CPU, inlet,
exhaust, board, fan RPM) and SMART disk temperatures (including disks behind
a Dell PERC/MegaRAID controller), combines related sensors sensibly (e.g.
averaging all drive temperatures instead of reacting to every disk
individually), smooths out short-lived spikes, and ramps fan speed up and
down gradually instead of slamming to 100%.

## How it works

1. **`dellfanctl discover`** probes `ipmitool sensor list` / `sdr elist
   full` and `smartctl --scan` / disk queries, classifies every sensor
   (cpu, inlet, exhaust, board, disk, fan_rpm, ...), and reports what it
   found against the approved inventory. It writes a default **policy** file
   if you don't have one yet. It never approves anything.
2. **`dellfanctl inventory approve`** (or the web UI) is the *only* thing
   that adopts hardware as the approved inventory. It re-probes first, so
   you always approve what is actually there.
3. **`dellfanctl run`** evaluates the gate before touching anything: probe
   hardware, compare against the approved inventory, and only then put the
   BMC into manual fan control. Every `poll_interval` (default 5s) it:
   - reads every sensor (IPMI in one batched call; SMART disks
     concurrently),
   - updates an exponential moving average (EMA) per sensor so a brief
     spike doesn't slam the fans,
   - aggregates each group (e.g. `avg` for disks, `max` for CPUs) and looks
     up the target fan percent on that group's curve,
   - takes the **max** across all enabled groups (the most demanding
     component wins),
   - ramps the commanded fan speed toward that target by at most
     `max_step_up_pct`/`max_step_down_pct` per tick, and holds steady
     before ramping *down* for `ramp_down_hold_ticks` ticks (so a brief dip
     doesn't cause hunting),
   - checks safety conditions every tick (see below) before applying
     anything.
4. Every `inventory.verify_interval` (default 15m) - and immediately after
   an approval or a policy change - it re-probes and re-checks the gate. If
   hardware has drifted it **hands control straight back to the iDRAC** and
   reports the pending change.
5. If any required sensor crosses its critical threshold, a fan reports
   dangerously low RPM (possible fan failure), or sensors can't be read
   reliably, `dellfanctl` **immediately hands control back to the iDRAC's
   own automatic algorithm** and stays there until conditions recover for
   `recover_good_ticks` consecutive ticks.
6. On normal shutdown (Ctrl-C / `systemctl stop`) it also hands control
   back to the iDRAC before exiting, so a stopped daemon never leaves fans
   stuck at a stale manual speed.

## Building

```sh
go build -o dellfanctl ./cmd/dellfanctl
```

Requires `ipmitool` and (for disk temperatures) `smartctl` on the target
machine, and typically root (or an ipmitool/smartctl setup that doesn't
need it) to talk to `/dev/ipmi0` and the storage controller. The binary has
no third-party dependencies beyond `gopkg.in/yaml.v3` - the MQTT client and
the Zabbix sender protocol are implemented natively.

## Quick install

Every tagged release (`.github/workflows/release.yml`) publishes a single
`linux/amd64` binary plus a `.sha256` checksum file as GitHub Release
assets. `install.sh` downloads the latest release, verifies the binary
against its checksum before touching anything, installs `ipmitool` and
`smartmontools`, installs the binary to `/usr/local/bin/dellfanctl`, runs
`dellfanctl discover` to generate `/etc/dellfanctl/config.yaml`, and writes
the systemd unit - but does **not** enable or start the service, so you can
review the generated config and dry-run it first (see [Safety
notes](#safety-notes)).

```sh
curl -fsSL https://raw.githubusercontent.com/ComputerComa/dellFanCrtl/master/install.sh | sudo bash
```

As with any script piped into a root shell, consider downloading and
reading it first instead:

```sh
curl -fsSLO https://raw.githubusercontent.com/ComputerComa/dellFanCrtl/master/install.sh
less install.sh
sudo bash install.sh
```

Run `sudo bash install.sh --help` for flags (pin a specific `--version`,
`--skip-packages`, `--skip-discover`, `--enable` to start the service
immediately instead of waiting for you to review it, etc).

`install.sh` assumes a regular Linux host with a writable `/`, a package
manager, and systemd - that doesn't describe every NAS OS. **On TrueNAS
SCALE, use the container image instead** (its root filesystem is replaced
on every update, so a plain binary + systemd unit installed by the script
above wouldn't survive one) - see
[`deploy/truenas/README.md`](deploy/truenas/README.md).

## Usage

```sh
# 1. Probe hardware, show what was found, write a default policy if needed.
sudo ./dellfanctl discover --config /etc/dellfanctl/config.yaml

# 2. Review the hardware and adopt it as the approved inventory.
sudo ./dellfanctl inventory status --config /etc/dellfanctl/config.yaml
sudo ./dellfanctl inventory approve --config /etc/dellfanctl/config.yaml --yes

# 3. ALWAYS dry-run first: logs every action without touching hardware.
sudo ./dellfanctl run --config /etc/dellfanctl/config.yaml --dry-run

# 4. A single real tick, to sanity-check actual fan response:
sudo ./dellfanctl run --config /etc/dellfanctl/config.yaml --once

# 5. Run for real (foreground; see install-service for a systemd unit).
sudo ./dellfanctl run --config /etc/dellfanctl/config.yaml

# Headless inspection of a running daemon (exit code 2 = approval pending):
sudo ./dellfanctl status --config /etc/dellfanctl/config.yaml
```

Escape hatches:

```sh
# Immediately hand fan control back to the iDRAC, no matter what state
# dellfanctl is in (or if it's not running at all).
sudo ./dellfanctl revert --config /etc/dellfanctl/config.yaml

# Force a specific manual fan speed once, for testing airflow/noise.
# Requires --yes since it changes real fan speed immediately.
sudo ./dellfanctl set-speed 40 --yes --config /etc/dellfanctl/config.yaml
```

### Running as a service

```sh
sudo ./dellfanctl install-service --config /etc/dellfanctl/config.yaml
sudo systemctl daemon-reload
sudo systemctl enable --now dellfanctl
journalctl -u dellfanctl -f
```

`install-service` only writes the unit file - it doesn't enable or start
anything, so you can review it first. See
`deploy/dellfanctl.service.example` for the template it's based on.

## Hardware inventory and approval

Policy and hardware are separate files:

| File | Contains | Who writes it |
|---|---|---|
| `config.yaml` | curves, thresholds, smoothing, safety, groups, reporting | you (or the web UI) |
| `inventory.yaml` | which sensors exist, where they are, their model/serial | **only** an explicit approval |

Sensors are discovered automatically - you never maintain a sensor list or
group membership in YAML. Groups select sensors from the approved inventory
by class (`classes: [disk]`), by name pattern (`match: "^Disk 1[0-9] "`), or
by explicit id, so a new drive joins `disks` on its own.

The daemon compares a fresh probe against the approved inventory and
categorises every difference:

| Category | Meaning |
|---|---|
| **added** | found by the probe, never approved |
| **missing** | approved, but the probe could not confirm it |
| **replaced** | same slot/address, different hardware - e.g. a drive swapped into the same bay with a new model or serial |
| **reclassified** | same sensor, different class, so it feeds a different group |
| **changed** | same sensor, different name or BMC-reported thresholds |
| **incomplete** | the probe could not read everything (a disk answered but reported no temperature, smartctl was unreachable, ...) |

Any non-empty category blocks manual fan control. The iDRAC stays in
automatic mode, and the pending state is reported through logs, the
`on_pending_cmd` hook, Prometheus metrics, MQTT, Zabbix, the status file and
the web UI. Nothing is ever adopted silently.

```sh
# Report drift (exit 0 = clean, 2 = approval pending, 1 = probe failed).
dellfanctl inventory status --config /etc/dellfanctl/config.yaml

# Adopt current hardware. Re-probes first; refuses an incomplete probe
# unless you pass --allow-incomplete. Policy is never touched.
dellfanctl inventory approve --config /etc/dellfanctl/config.yaml --yes
```

Approval adopts the new inventory while **preserving tuned curves and every
other policy setting**: `config.yaml` is not rewritten, and sensors that
already existed keep their IDs, so per-sensor overrides keep pointing at the
same thing.

> **Behaviour change from v1:** a like-for-like drive swap in the same bay
> used to be invisible by design. It is now reported as `replaced` and
> requires approval, because the drive behind a sensor that drives your fan
> curve is no longer the one you reviewed.

## Upgrading from v1 (migration)

A pre-v2 config carries sensors, per-sensor thresholds and explicit group
membership in one file. Two ways to move to the v2 split:

```sh
# Recommended: explicit, rewrites the policy file (backup kept).
sudo dellfanctl migrate --config /etc/dellfanctl/config.yaml --yes
```

`migrate`:

1. writes the existing sensor list to `inventory.yaml` as the approved
   inventory (this is your already-reviewed hardware - not a fresh probe);
2. converts groups whose membership was an explicit id list into class
   selectors when every referenced sensor shares one class (mixed groups
   keep their explicit ids);
3. turns hand-tuned per-sensor values into sparse `sensor_overrides` -
   only values that differ from what discovery would produce, so the policy
   stays class-oriented;
4. rewrites `config.yaml` as v2 policy with a timestamped
   `config.yaml.bak-YYYYMMDD-HHMMSS` backup. The YAML round-trip does **not**
   preserve comments, so diff the backup before deleting it.

If you start `dellfanctl run` on a v1 config without migrating, the daemon
adopts the legacy `sensors:` block as the approved inventory (logging a
warning) so an upgraded install keeps working, and still refuses manual
control if live hardware differs from it. Pass `--no-auto-migrate` to
disable that. Either way, **live hardware is always verified against the
approved inventory** - auto-migration adopts what you already reviewed, it
never accepts a hardware change.

Things to check after migrating:

- `dellfanctl inventory status` - confirms the approved inventory matches
  reality before you trust the curves again. **Expect differences on the
  first run**: a v1 config never recorded model, serial or IPMI entity, so
  those show up as `changed`/`replaced`, and any sensor the old config
  didn't list shows up as `added`. Review them and run
  `dellfanctl inventory approve`; until you do, `run` keeps the iDRAC in
  automatic mode.
- `dellfanctl run --dry-run` - the sensors feeding a preserved curve may
  have changed.
- Any hand-added custom group keeps its explicit `sensor_ids`; the daemon
  logs a warning for references that no longer resolve.
- Hand-tuned thresholds survive as `sensor_overrides`, so approving new
  hardware does not reset them.

## Config file

See [`config.example.yaml`](config.example.yaml) for a fully-commented
example. Key things worth understanding:

- **Groups** decide what actually drives the fan curve. `aggregation: avg`
  is used for disks (a fleet of drives should be averaged, not have every
  individual drive's temperature separately spike the fans); `max` is used
  for CPUs and board sensors (the hottest one should win). Only `enabled:
  true` groups affect fan speed; discovery leaves `inlet`/`exhaust` groups
  present but disabled by default, since ambient intake/exhaust temperature
  alone is a weak signal of actual component load.
- **`sensor_overrides`** are sparse per-sensor exceptions (thresholds, min
  RPM, `disabled`, `required`). `sensor` matches an exact id, an exact
  identity key such as `smart:/dev/bus/0:megaraid,3`, or a regex against
  the sensor's name/id. Later matching entries win. Reach for these only
  when one sensor genuinely differs from its class.
- **`required`** is derived at runtime: every sensor in an enabled group,
  plus all fan RPM sensors. If such a sensor goes unreadable for more than
  `safety.max_consecutive_errors` ticks, the daemon falls back to the
  iDRAC. An override can pin it either way.
- **`dell.zones`**: `["0xff"]` (all zones at once) works on most 13G+
  PowerEdge boards. If fans don't respond, try one byte per physical fan
  instead, e.g. `["0x00","0x01","0x02","0x03","0x04","0x05"]`.
- **`safety.global_crit_c`** is the fallback ceiling used for any
  temperature sensor that doesn't have its own `crit_c`. Discovery
  pre-fills each IPMI sensor's `crit_c`/`warn_c` from the BMC's own
  upper-critical/upper-non-critical thresholds where available.

## Web UI

```yaml
webui:
  enabled: true
  listen_addr: "127.0.0.1:9837"
  auth_token: ""        # set this before binding anything but loopback
```

The UI serves:

- **Dashboard** - current mode (manual / iDRAC automatic + why), commanded
  and desired fan percent, group aggregates, and every sensor reading.
- **Hardware** - the approved inventory (including model/serial) plus live
  readings.
- **Inventory** - the pending differences, a re-probe button, and the
  approval action (with an explicit confirmation checkbox).
- **Groups & curves** - edit classes, patterns, aggregation and curve
  points; add a group.
- **Reporting** - configure Prometheus, StatsD, MQTT and Zabbix.

Edits are validated and written atomically; the running daemon picks them up
on its next tick. The UI binds to loopback by default because approving an
inventory and editing fan curves are privileged operations; when
`auth_token` is set, every request needs `Authorization: Bearer <token>` (or
`?token=`). It is plain HTTP - put it behind a reverse proxy or an SSH
tunnel if you need more.

The UI is optional: every action has a CLI equivalent, and the daemon stays
fully usable headless.

## Reporting

Every integration publishes from the same discovered sensor model.

### Prometheus

Enable the HTTP exporter in each daemon's config. It serves `/metrics` on
all IPv4 interfaces by default. For a separate Prometheus server, allow
TCP port 9836 from the scraper. Set `listen_addr` to a private IP to limit
which interface accepts connections. The endpoint serves plain HTTP
without authentication.

```yaml
prometheus:
  enabled: true
  listen_addr: "0.0.0.0:9836"
```

Add a scrape job to your Prometheus configuration, using addresses your
scraper can reach:

```yaml
scrape_configs:
  - job_name: dellfanctl
    scrape_interval: 5s
    static_configs:
      - targets: ["artemis:9836", "stornator:9836"]
```

Existing metrics are unchanged (`dellfanctl_pwm_desired`,
`dellfanctl_pwm_commanded`, `dellfanctl_temp_cpu`, `dellfanctl_fan_rpm{fan=...}`
and, while `compat.legacy_fan_names` is true, `dellfanctl_fan_<name>_rpm`).
On top of those, the discovered sensor model is exposed as labelled series:

```
dellfanctl_sensor_value{sensor="smart-disk-3",class="disk",name="Disk 3 Temp (ST4000VN008)",source="smart"} 34.00
dellfanctl_sensor_stale{sensor="smart-disk-3",...} 1
dellfanctl_mode{mode="manual"} 1
dellfanctl_pending_approval 0
dellfanctl_discovery_incomplete 0
dellfanctl_inventory_approved 1
dellfanctl_inventory_sensors 24
dellfanctl_inventory_drift 0
```

Use `up{job="dellfanctl"}` for endpoint availability and
`time() - dellfanctl_last_tick_timestamp_seconds` to detect a stalled
control loop even when the endpoint responds. If you only use Prometheus,
set `statsd.enabled: false`.

### StatsD telemetry

Set `statsd.enabled: true` to send per-tick gauges to the local Netdata
StatsD listener at `127.0.0.1:8125`. The default prefix is `dellfanctl`.
Metrics cover desired and commanded PWM, temperatures, fan RPM, and
`fault_active` (1 during safety fallback). The StatsD wire format is
deliberately unchanged - the new per-sensor series are not flattened onto
it, because StatsD has no labels and would turn them into unbounded metric
names.

`heartbeat` sends 1 every tick. UDP heartbeat samples stop when the daemon
stops. Netdata holds the last displayed gauge value by default. For a
visible gap during silence, enable `gaps on gauges` in Netdata and account
for the daemon's poll interval. See the [Netdata StatsD collector documentation](https://learn.netdata.cloud/docs/collecting-metrics/statsd).

### MQTT and Home Assistant

```yaml
mqtt:
  enabled: true
  broker: "192.168.1.10"
  port: 1883
  username: ""
  password: ""
  node_id: "artemis"          # defaults to the hostname
  topic_prefix: "dellfanctl"
  ha_discovery: true
  discovery_prefix: "homeassistant"
  retain: true
  publish_interval: 5s
```

Topics published under `<topic_prefix>/<node_id>/`:

| Topic | Payload |
|---|---|
| `sensor/<sensor id>/state` | smoothed value, or `unknown` when unreadable |
| `pwm_desired/state`, `pwm_commanded/state` | percent |
| `mode/state` | `manual`, `auto_pending`, `auto_incomplete`, `auto_fallback` |
| `reason/state` | why the daemon is not in manual mode |
| `pending_approval/state`, `fault_active/state`, `discovery_incomplete/state` | `ON`/`OFF` |
| `availability` | `online`/`offline` (retained, with a last will) |

With `ha_discovery: true`, retained discovery configs are published to
`homeassistant/sensor/dellfanctl_<node>_<sensor>/config` (and
`binary_sensor` for the problem flags), so every sensor appears as an entity
automatically - no YAML in Home Assistant. The client is a native MQTT 3.1.1
publisher (QoS 0/1, keepalive, last will, reconnect with backoff), so no
extra module is required.

### Zabbix

```yaml
zabbix:
  enabled: true
  server: "192.168.1.20"
  port: 10051
  host: "artemis"             # must match the host name in Zabbix
  key_prefix: "dellfanctl"
  send_discovery: true
  discovery_key: "dellfanctl.sensors.discovery"
  group_discovery_key: "dellfanctl.groups.discovery"
  publish_interval: 30s
```

dellfanctl speaks the Zabbix sender (trapper) protocol natively - no agent,
no extra module. Readings are sent as trapper values and low-level
discovery data is sent to `discovery_key` / `group_discovery_key`, so **one
item prototype creates items for new sensors** instead of you maintaining an
item per metric.

Keys published (prefix `dellfanctl.`):

| Key | Type |
|---|---|
| `sensor[<sensor id>]` | float, smoothed reading |
| `sensor.stale[<sensor id>]` | 0/1 |
| `group[<group name>]`, `group.fan_pct[<group name>]` | float |
| `pwm.desired`, `pwm.commanded` | float |
| `mode` | string |
| `pending_approval`, `discovery_incomplete`, `fault_active` | 0/1 |
| `drift` | count of pending differences |
| `last_tick` | unix timestamp |

LLD macros: `{#SENSOR.ID}`, `{#SENSOR.NAME}`, `{#SENSOR.CLASS}`,
`{#SENSOR.SOURCE}`, `{#SENSOR.UNIT}`, `{#SENSOR.ADDR}`, `{#SENSOR.MODEL}`,
`{#SENSOR.SERIAL}`, and `{#GROUP.NAME}` / `{#GROUP.LABEL}` /
`{#GROUP.AGGREGATION}` for groups.

[`deploy/zabbix/template.yaml`](deploy/zabbix/template.yaml) is a starting
point for the template (discovery rule + item prototypes + state items). It
was written by hand against the Zabbix 6.0 export schema and has **not** been
imported into a live server - expect to adjust it on first import.

## Safety notes

- This tool issues raw IPMI commands that bypass the iDRAC's own thermal
  protection logic while in manual mode. Bad configuration (or bad luck)
  really can overheat hardware. Always: review the approved inventory,
  `--dry-run` before running for real, and keep the safety thresholds
  (`crit_c`, `global_crit_c`, `min_rpm`) comfortably inside your hardware's
  actual limits, not at them.
- The manual-mode/set-speed/auto-mode raw commands (`0x30 0x30 ...`) are
  the widely-documented Dell PowerEdge OEM commands and are known to work
  across most 11G-15G generations, but BMC firmware varies. Test on a
  system you can physically get to.
- The safety fallback reverts to automatic control on: a sensor crossing
  its critical threshold, a fan reporting suspiciously low RPM, or
  sustained polling failures. It does **not** replace physically checking
  on a new deployment for the first while.
- **The fallback is silent unless you wire up something to notice it.**
  100% fan noise at 9pm because a required sensor went stale is the
  fallback working correctly, not a malfunction - but finding out an hour
  later because the fans were loud isn't good enough. Set
  `safety.on_fallback_cmd` (any command/webhook - ntfy, Pushover, `wall`,
  whatever) and/or watch the StatsD `fault_active` gauge.
- **The same is true for a pending inventory change.** The daemon is safe -
  it keeps the iDRAC in automatic mode - but nothing will change until you
  approve. Set `safety.on_pending_cmd`, watch
  `dellfanctl_pending_approval`, or poll `dellfanctl status` (exit code 2)
  from cron.

## Repository layout

```
cmd/dellfanctl/       CLI entry point and subcommands
internal/execx/       subprocess execution helper (timeouts, error capture)
internal/ipmi/        ipmitool sensor parsing + Dell OEM raw fan commands
internal/smart/       smartctl disk discovery + temperature reading
internal/classify/    sensor name/entity -> class heuristics
internal/model/       policy schema, defaults, validation, YAML I/O
internal/inventory/   approved hardware inventory, drift detection, approval
internal/state/       shared runtime snapshot (control loop, UI, reporting)
internal/curve/       fan curve interpolation
internal/discover/    hardware probing -> candidate inventory / legacy config
internal/control/     the poll/smooth/ramp/fail-safe loop + inventory gate
internal/prometheus/  HTTP scrape exporter
internal/statsd/      non-blocking UDP gauge publisher
internal/mqtt/        native MQTT 3.1.1 publisher
internal/zabbix/      native Zabbix sender (trapper) protocol
internal/reporting/   reporting sinks (MQTT + HA discovery, Zabbix + LLD)
internal/webui/       operator web interface
internal/app/         wiring: policy, inventory, gate, sinks, UI
internal/version/     shared version string
config.example.yaml   annotated example policy
deploy/               systemd unit template, Zabbix template, TrueNAS app
install.sh            curl-pipeable installer (see Quick install above)
Dockerfile            container image (used by deploy/truenas/, GHCR release)
.github/workflows/    release workflow (builds + publishes the binary and image)
```

## TrueNAS SCALE / Docker

`ghcr.io/computercoma/dellfanctl` is published alongside every tagged
release, built from the [`Dockerfile`](Dockerfile) in this repo (same
binary, `ipmitool` + `smartmontools` baked in). This is the recommended
way to run dellfanctl on TrueNAS SCALE or any other host where you'd
rather not install a binary/systemd unit directly onto the OS - see
[`deploy/truenas/README.md`](deploy/truenas/README.md) for the full
walkthrough. Docker is optional: the binary runs natively on any Linux host
with `ipmitool` and `smartmontools`.
