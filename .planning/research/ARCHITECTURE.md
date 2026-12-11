# Architecture Research

**Domain:** Linux daemon controlling Dell PowerEdge fans via IPMI + SMART, with an embedded operator web UI — **Rust port of an existing Go 1.24.4 system**
**Researched:** 2026-12-11
**Confidence:** MEDIUM-HIGH overall (HIGH on claims derived from reading the Go source in this repo; MEDIUM on Rust crate/API claims, which are cross-checked against docs.rs + crates.io)

> **Scope note.** This document does **not** re-describe the existing system — see `.planning/codebase/ARCHITECTURE.md`. It answers one question: *how should the same system be structured in Rust?* Every recommendation is anchored to a specific line of the Go implementation so the port can be audited for parity.

---

## Standard Architecture

### System Overview

The Rust port keeps the Go layering but changes **three structural things**: the control loop owns its own runtime and its own state (no shared mutex), the gate verdict is published rather than awaited inside the tick, and telemetry leaves the tick through a channel rather than a direct call.

```text
┌───────────────────────────────────────────────────────────────────────────┐
│ CLI (clap)  ·  discover | inventory | run | status | revert | set-speed    │
│             ·  migrate | install-service | version                        │
└───────────────────────────────────┬───────────────────────────────────────┘
                                    ▼
┌───────────────────────────────────────────────────────────────────────────┐
│ app — composition root                                                    │
│  · resolves paths, builds registry, spawns runtimes, owns shutdown order  │
│  · implements webui::Backend + gate::Gate (as Go's App does)              │
└───────┬───────────────────────────┬───────────────────────────────┬───────┘
        │                           │                               │
        ▼                           ▼                               ▼
┌───────────────────┐   ┌────────────────────────────┐   ┌──────────────────┐
│ HTTP runtime       │   │ CONTROL THREAD             │   │ FAN-OUT TASK     │
│ (multi-thread)     │   │ (dedicated OS thread,      │   │ (on HTTP runtime │
│  webui (axum)      │   │  current-thread runtime)   │   │  or its own)     │
│  · TLS / sessions  │   │                            │   │  status writer   │
│  · CSRF middleware │   │  ControlCore  ← owns ALL   │   │  sink registry   │
│  · askama views    │   │  safety state, no mutex    │   │   (v1: empty)    │
└───────┬───────────┘   │                            │   └────────┬─────────┘
        │               │  apply_tick pipeline       │            │
        │ reads         │  gate → trip → recover →   │ reads      │ reads
        │ (lock-free)   │  curve → ramp → command    │ (lock-free)│
        ▼               └──────┬──────────────┬──────┘            ▼
┌──────────────────────────────┴──┐        │          ┌──────────────────────┐
│ state::Store                    │◄───────┘          │ telemetry::Sink      │
│  ArcSwap<Snapshot>  (wait-free  │  store()          │  Box<dyn Sink>       │
│  reads; single writer = tick)   │                   │  publish(Arc<Snap>)  │
└─────────────────────────────────┘                   └──────────────────────┘
        ▲                                               ▲
        │ reads                                         │ mpsc<Arc<Snapshot>>
        └──────────────────┬────────────────────────────┘
                           │
┌──────────────────────────┴────────────────────────────────────────────────┐
│ gate::Gate (single-flight probe task)                                    │
│  discover::Probe → inventory::Diff → GateVerdict                          │
│  published to ArcSwap<GateVerdict>; tick reads, never blocks on a probe  │
└───────────────────────────────────────────────────────────────────────────┘
                           │
                           ▼
┌───────────────────────────────────────────────────────────────────────────┐
│ execx — bounded subprocess boundary (ipmitool, smartctl, /bin/sh hooks)  │
│  tokio::process::Command + kill_on_drop + process_group + timeout        │
└───────────────────────────────────────────────────────────────────────────┘
```

### Component Responsibilities

| Component | Responsibility | Communicates With | Rust implementation |
|-----------|----------------|-------------------|---------------------|
| `model` | Policy/config types, validation, atomic YAML I/O, group resolution, overrides | every layer | `serde` structs, `#[serde(rename)]` mirroring Go yaml tags, hand-written `GoDuration` |
| `inventory` | Approved hardware record, drift diff, approval merge, atomic save | `model`, `discover`, `gate`, `app`, `webui` | pure functions over `model::Sensor`; `tempfile` + `rename` |
| `state` | `Snapshot`, `GateStatus`, `Mode`, `Store` | `control` (writer), `webui`/sinks (readers) | `ArcSwap<Snapshot>` |
| `execx` | Run external binaries with a bounded timeout, separate stdout/stderr | `ipmi`, `smart`, `control` (hooks) | `tokio::process::Command`; `Runner` trait for fakes |
| `ipmi` | Parse `ipmitool sensor list` / `sdr elist full`; build Dell OEM raw commands | `execx`, `model` | pure parsers + thin command fns |
| `smart` | Parse `smartctl --scan -j` and `-A -j` / `-a -j` | `execx` | `serde_json` into local structs |
| `classify` | Sensor class + display-name derivation | `model` | pure functions (port verbatim) |
| `discover` | Probe hardware → candidate inventory + completeness report | `ipmi`, `smart`, `classify`, `inventory` | one `probe_sensors` fn (as Go) |
| `curve` | Linear interpolation with endpoint clamping | `control`, `webui` | pure function (port verbatim) |
| `gate` | `Gate` trait + the `App`-backed implementation; single-flight probe | `discover`, `inventory`, `app` | `ArcSwap<GateVerdict>` + `tokio::sync::Notify` |
| `control` | **The safety state machine.** Poll, smooth, aggregate, trip, recover, ramp, command | `execx`, `ipmi`, `smart`, `curve`, `state`, `gate` (reads verdict) | private `ControlCore` owned by the loop thread; **no mutex** |
| `telemetry` | `Sink` / `SinkFactory` traits, registry, fan-out task, status-file writer | `state`, `model` | `Box<dyn Sink>`, `mpsc::Sender<Arc<Snapshot>>` |
| `webui` | axum router, askama views, embedded assets, TLS, session auth, CSRF | `app` (via `Backend`), `state` (reads) | `axum` + `axum-server`/`rustls` + `tower-sessions` |
| `app` | Composition root; runtimes, registry, shutdown ordering; `Backend` + `Gate` impls | everything | plain struct, explicit `build_*` fns |
| `cli` (bin) | Verb dispatch, flags, exit codes, signal handling | `app`, `model`, `ipmi` | `clap` derive, `std::process::exit` codes |

**Hard dependency rules (enforce with `pub(crate)` + module graph review, or with a workspace if compile time demands it):**

- `control` **must not** import `webui`, `telemetry`, `app`, or `gate`'s implementation — only the `gate::Gate` trait and `state` types. This is what makes the safety core testable in isolation.
- `webui` **must not** import `control`. It reads `state::Store` and talks to `app` through `Backend`.
- `model` and `inventory` stay dependency-light (`serde` + `yaml` + `std`) to keep the cycle-freedom the Go packages have.

---

## Recommended Project Structure

Start as **one binary crate with modules**, not a 14-crate workspace. The Go `internal/` package split existed to dodge import cycles; Rust modules with `pub(crate)` give the same encapsulation without workspace ceremony, and a ~7k-line port does not need the compile-time parallelism. Revisit a workspace only if a clean `cargo build` exceeds ~60 s.

```text
dellfanctl/
├── Cargo.toml
├── rust-toolchain.toml
├── deny.toml                      # cargo-deny: licences, advisories, bans
├── src/
│   ├── main.rs                    # bin entry → cli::run()
│   ├── lib.rs                     # pub mod declarations; #![forbid(unsafe_code)]
│   ├── cli/
│   │   ├── mod.rs                 # clap derive, verb dispatch, exit codes
│   │   ├── run_cmd.rs             # `run` — signals → app::run
│   │   ├── inventory_cmd.rs       # `inventory status|approve` (exit 2 when pending)
│   │   ├── status_cmd.rs          # `status` — reads status.json
│   │   ├── migrate_cmd.rs
│   │   ├── install_service.rs
│   │   └── set_speed.rs           # the ONE deliberate gate bypass (needs --yes)
│   ├── model/
│   │   ├── mod.rs
│   │   ├── config.rs              # Config, Smoothing, Safety, DellRaw, validate()
│   │   ├── policy.rs              # Sensor, Group, overrides, ResolveGroups, MarkRequired
│   │   ├── duration.rs            # GoDuration — exact time.ParseDuration grammar
│   │   └── io.rs                  # load / save_atomic / defaults / legacy detection
│   ├── inventory/
│   │   ├── mod.rs                 # Inventory, Drift, Diff, Approve, ApprovalReport
│   │   └── io.rs                  # load / save (0o600) / exists
│   ├── state/
│   │   ├── mod.rs                 # Mode, SensorReading, GroupReading, GateStatus, Snapshot
│   │   └── store.rs               # Store { ArcSwap<Snapshot>, AtomicU64 seq }
│   ├── execx/
│   │   ├── mod.rs                 # Runner trait, RunOutput, timeout, kill-on-drop
│   │   └── fake.rs                # #[cfg(test)] scripted Runner
│   ├── ipmi/                      # parsers + raw-command builders
│   ├── smart/                     # smartctl JSON
│   ├── classify/
│   ├── discover/                  # probe.rs (probe_sensors), report.rs
│   ├── curve/
│   ├── gate/
│   │   ├── mod.rs                 # Gate trait, GateVerdict, ApprovedSensors, ManualPermit
│   │   └── app_gate.rs            # probe + diff + verdict, single-flight
│   ├── control/
│   │   ├── mod.rs
│   │   ├── core.rs                # ControlCore: all safety state, no locks
│   │   ├── tick.rs                # apply_tick — the ordered pipeline
│   │   ├── poll.rs                # IPMI batch + bounded SMART fan-out
│   │   ├── safety.rs              # safety_trip / safety_clear (pure over &SensorState)
│   │   ├── ramp.rs                # ramp_toward (pure)
│   │   ├── snapshot.rs            # build Snapshot from core state
│   │   └── hooks.rs               # JoinSet-backed /bin/sh hook runner
│   ├── telemetry/
│   │   ├── mod.rs                 # Sink, SinkFactory, Registry
│   │   ├── fanout.rs              # mpsc → sinks + status writer
│   │   └── status_file.rs         # throttled atomic JSON writer (a sink-shaped subscriber)
│   ├── webui/
│   │   ├── mod.rs                 # Router, Backend trait
│   │   ├── auth.rs                # session layer, login/logout, password verify
│   │   ├── csrf.rs                # Origin/Sec-Fetch-Site + synchronizer token middleware
│   │   ├── tls.rs                 # rustls config; operator PEM or rcgen self-signed
│   │   ├── exposure.rs            # fail-closed bind validation (called from Config::validate)
│   │   ├── handlers/              # dashboard, hardware, inventory, groups, reporting, api
│   │   ├── forms.rs               # form → policy patches
│   │   └── views/                 # askama templates (layout, partials, pages)
│   │       └── static/            # rust-embed'd css/js
│   └── app/
│       ├── mod.rs                 # App, Options, run()
│       ├── backend.rs             # impl webui::Backend
│       └── runtime.rs             # two-runtime setup, CancellationToken, shutdown order
├── tests/
│   ├── parity_config.rs           # loads the shipped config.example.yaml + fixtures
│   ├── parity_inventory.rs        # inventory round-trip / diff golden files
│   ├── safety_transitions.rs      # table-driven apply_tick transitions
│   ├── cli_golden.rs              # stdout + exit codes vs captured Go output
│   └── webui_auth.rs              # every route unauthenticated → 401/403
└── fixtures/
    ├── go-golden/                 # captured Go CLI + status.json + probe output
    └── ipmitool/                  # canned `sensor list` / `sdr elist full` text
```

### Structure Rationale

- **`control/` split into `core` / `tick` / `safety` / `ramp` / `poll` / `snapshot` / `hooks`.** The Go `control.go` is 1,003 lines because poll, gate, smoothing, safety, ramp, telemetry and status-file I/O all live in one struct. Splitting by *concern* (not by layer) lets `safety.rs` and `ramp.rs` be pure functions over an immutable `&SensorStates` slice — directly testable without spawning a loop or a subprocess. `core.rs` holds the state; `tick.rs` holds the ordered pipeline. This is the single most important structural change and it is what makes the "1,003-line highly coupled state machine" tractable.
- **`gate/` is its own module, not a method on `app`.** In Go, `App` implements both `control.Gate` and `webui.Backend`, which is what makes `App` a god-object and forces the `gateMu`/`mu` lock-ordering comment in `Approve`. Splitting `gate::app_gate::AppGate` out means `app` composes rather than implements, and the probe path can be single-flighted without touching the control loop.
- **`telemetry/` exists in v1 with zero concrete sinks.** The trait, registry and fan-out task land now; MQTT/Zabbix/Prometheus/StatsD are added later as `SinkFactory` impls. This is the "plugin boundary" requirement — the boundary is real and exercised from day one, the implementations are deferred.
- **`execx/fake.rs`.** The operator declined a hardware test harness. A `Runner` trait at the subprocess boundary is *not* a hardware harness — it is a seam that lets `control` tests script `ipmitool`/`smartctl` responses (including timeouts and non-zero exits) without a BMC. Without it, the highest-risk code in the port has zero automated coverage. **Flag this as a roadmap decision, not a settled one** (see Anti-Patterns / Open Questions).
- **`webui/exposure.rs` called from `Config::validate`.** The "refuse to start on non-loopback without TLS + credentials" rule must fire at config load, before any hardware is touched, so `dellfanctl run` fails fast and `dellfanctl status`/`discover` are unaffected.
- **`cli/set_speed.rs` isolated.** It is the one place that mints a `ManualPermit` without a gate verdict. Keeping it in its own file makes the audit surface obvious.

---

## Architectural Patterns

### Pattern 1: The control loop owns a private runtime on a dedicated OS thread

**What:** `app::runtime` builds **two** tokio runtimes. The control loop runs on a `std::thread::spawn`ed thread that owns a `current_thread` runtime; the HTTP server and the fan-out task run on a `multi_thread` runtime on the main thread. Both share one `tokio_util::sync::CancellationToken`.

**When:** Always, for this system. The tick is the safety-critical path; nothing that happens in the web UI (a TLS handshake storm, a slow template render, an operator hammering "rescan") may delay it.

**Trade-offs:**
- *Pro:* structural isolation — a saturated HTTP runtime cannot starve the tick. `tokio::process::Command::spawn()` is a **synchronous** fork/exec, so on a shared multi-thread runtime it blocks a worker; on the loop's own runtime it only blocks the loop, which is the loop's own work.
- *Pro:* shutdown ordering becomes explicit and correct: signal → cancel token → control thread reverts the iDRAC to automatic → HTTP graceful shutdown → join.
- *Con:* two runtimes to reason about; `tokio::process` needs a runtime handle, so all subprocess work must stay inside the loop thread (it does — probes and commands are tick work).
- *Con:* the loop cannot use `spawn_blocking` meaningfully (there is nothing to offload); it must stay `current_thread` and be careful never to block on a channel `send`.

**Example:**
```rust
// app/runtime.rs
pub fn spawn_control_loop(
    core: ControlCore,
    cmd_rx: mpsc::Receiver<ControlCommand>,
    cancel: CancellationToken,
) -> std::thread::JoinHandle<ControlExit> {
    std::thread::Builder::new()
        .name("dellfanctl-control".into())
        .spawn(move || {
            // A private current-thread runtime: nothing else can occupy it.
            let rt = tokio::runtime::Builder::new_current_thread()
                .enable_all()          // io + time + process + signal
                .build()
                .expect("control runtime");
            rt.block_on(run_control_loop(core, cmd_rx, cancel))
        })
        .expect("spawn control thread")
}

async fn run_control_loop(
    mut core: ControlCore,
    mut cmd_rx: mpsc::Receiver<ControlCommand>,
    cancel: CancellationToken,
) -> ControlExit {
    // Parity with Go: evaluate the gate, then enter manual or hold auto,
    // BEFORE the loop starts (control.go:201-212).
    core.startup(&cancel).await;

    // NOTE: MissedTickBehavior must be set deliberately.
    // Go's time.Ticker DROPS ticks when the consumer is slow.
    // tokio::time::interval defaults to Burst, which would fire a catch-up
    // burst of IPMI fan commands after one slow tick. Use Delay.
    let mut ticker = tokio::time::interval(core.poll_interval());
    ticker.set_missed_tick_behavior(MissedTickBehavior::Delay);
    // interval() fires immediately, matching Go's explicit first tick
    // (control.go:231). Do NOT also call tick() manually or you double-poll.

    loop {
        tokio::select! {
            // Bias toward shutdown so a slow tick cannot swallow the signal.
            biased;
            _ = cancel.cancelled() => break,
            _ = ticker.tick() => {
                // Drain commands at the tick boundary, never mid-tick.
                while let Ok(cmd) = cmd_rx.try_recv() { core.apply(cmd); }
                core.tick(&cancel).await;   // runs to completion, like Go
            }
        }
    }
    core.shutdown().await   // revert_on_exit + hookWG-equivalent join
}
```

> **Parity traps in this pattern.** (a) `MissedTickBehavior::Burst` is the default and is **wrong** here — Go's `time.Ticker` drops missed ticks. Use `Delay`. (b) `tokio::select!` around the *tick body* would let cancellation abandon a half-applied tick; Go runs `c.tick(ctx)` to completion and only cancels the subprocesses via ctx. Keep the `select!` around the *wait*, not the body. (c) `interval()` fires its first tick at t=0, so the explicit pre-loop `c.tick(ctx)` in Go is already covered — do not do both.

---

### Pattern 2: A command channel replaces the controller mutex

**What:** `ControlCore` is owned exclusively by the control thread. There is no `mu`. Everything the web UI or CLI wants to change — invalidate gate, reconfigure policy, swap sinks, set status path — is a `ControlCommand` sent on a bounded `mpsc` and drained at the next tick boundary.

**When:** Always. Go's `Controller.mu` is held for the *entire* `applyTick`, which includes a hardware probe that can take up to 90 s (`control.go:754-781` → `App.Evaluate` → `discover.Probe` with `ProbeTimeoutOr(90s)`), and also includes `publishTelemetry` → `store.Publish` + every `sink.Publish` + `writeStatus` (temp-file write + rename) at `control.go:759-761`. `App.Approve` carries an explicit comment about the resulting lock-ordering hazard (`app.go:233-235`). A `std::sync::MutexGuard` held across `.await` is `!Send`, so `tokio::spawn` would reject it — the port is *forced* to resolve this, which is a gift.

**Trade-offs:**
- *Pro:* the lock-ordering hazard disappears. There is exactly one writer of safety state and it is the tick.
- *Pro:* "apply at tick boundary" is a stronger guarantee than "apply under a mutex" — a policy reload can never interleave with a half-computed ramp.
- *Pro:* trivially testable — `ControlCore::apply(cmd)` is a pure-ish state transition.
- *Con:* commands are applied at most one poll interval late. Acceptable: `poll_interval` defaults to seconds, and every command is an operator action.
- *Con:* the channel must be bounded and the sender must use `try_send` with a logged drop, or a stuck control thread would block HTTP handlers.

**Example:**
```rust
// control/mod.rs
pub enum ControlCommand {
    InvalidateGate,
    Reconfigure(Arc<model::Config>),   // curves, thresholds, smoothing
    SetStatusPath(PathBuf),
    SetSinks(SinkSet),                 // Arc<Vec<Arc<dyn Sink>>>; caller closes the old set
    Shutdown,
}

// app/backend.rs — the webui::Backend impl
impl Backend for App {
    async fn save_policy(&self, cfg: model::Config) -> Result<(), BackendError> {
        cfg.validate()?;                       // includes webui::exposure::validate
        model::save_atomic(&self.cfg_path, &cfg)?;
        let cfg = Arc::new(cfg);
        self.cfg.store(Arc::clone(&cfg));      // ArcSwap<Config>, read by the UI
        // Non-blocking: if the control thread is wedged we log and drop,
        // never stall the HTTP handler.
        if let Err(e) = self.cmd_tx.try_send(ControlCommand::Reconfigure(cfg)) {
            tracing::error!(%e, "control loop not accepting policy reload");
            return Err(BackendError::Unavailable);
        }
        self.gate.invalidate();                 // forces the next verdict to re-probe
        Ok(())
    }
}
```

---

### Pattern 3: Fail-closed by type, not by convention

**What:** Three type-level devices make "the daemon never takes over the fans on trust" a compile-time property:

1. `Gate::evaluate` returns `GateVerdict`, **not** `Result<GateVerdict, E>`. Every failure is mapped to `Blocked` inside the implementation. There is no `Err` arm for a caller to forget.
2. `GateVerdict::Allowed` carries an `ApprovedSensors` value that only the gate module can construct.
3. `ipmi::set_manual_mode` and `ipmi::set_fan_percent` require a `ManualPermit` argument. `ManualPermit` has no public constructor; `control` mints it only from `ApprovedSensors`, and `cli::set_speed` mints it only behind `--yes`.

**When:** Always, for the fan-command path. This is the direct structural expression of the project's Core Value.

**Trade-offs:**
- *Pro:* a future maintainer cannot call `set_fan_percent` from a new code path without consciously obtaining a permit. The safety property stops being a code-review property.
- *Pro:* `set_auto_mode` needs **no** permit, which encodes "handing control back is always safe" in the signature.
- *Con:* a small amount of ceremony in `control` and `cli::set_speed`. Worth it.
- *Con:* this is the one place where the port deliberately departs from a literal Go transliteration. The *behaviour* is identical; only the enforcement mechanism differs. Document it in the phase plan so reviewers do not "simplify" it away.

**Example:**
```rust
// gate/mod.rs
pub enum GateVerdict {
    Allowed(ApprovedSensors),
    Blocked(BlockedReason),
}

/// Only constructible inside `gate`. Carries the effective sensor set.
pub struct ApprovedSensors { inner: Vec<model::Sensor>, inventory_path: PathBuf }
impl ApprovedSensors { pub(crate) fn new(..) -> Self { .. } }

pub enum BlockedReason { NoInventory, UnreadableInventory(String), Drift(DriftCounts),
                         Incomplete(Vec<String>), ProbeFailed(String) }

#[async_trait] // or a boxed-future alias; only the impl is async
pub trait Gate: Send + Sync + 'static {
    /// Infallible by construction. Implementations MUST map every error to
    /// `Blocked`. There is deliberately no `Result` in this signature.
    async fn evaluate(&self, cx: &Cancel) -> GateVerdict;
    fn latest(&self) -> GateVerdict;   // lock-free read of the last verdict
    fn invalidate(&self);
}

// ipmi/mod.rs
pub struct ManualPermit(());
impl ManualPermit {
    /// The single audited escape hatch. `cli::set_speed` only.
    #[doc(hidden)]
    pub fn operator_override() -> Self { ManualPermit(()) }
}
pub async fn set_manual_mode(cx: &Cancel, bin: &Path, dell: &DellRaw, _: &ManualPermit) -> Result<()>;
pub async fn set_auto_mode(cx: &Cancel, bin: &Path, dell: &DellRaw) -> Result<()>;  // no permit
pub async fn set_fan_percent(cx: &Cancel, bin: &Path, dell: &DellRaw, pct: u8, _: &ManualPermit) -> Result<()>;
```

> **Behavioural parity to preserve in the gate.** Go's `evaluate` (`app.go:157-214`) sets `status.OK = Approved && !Pending && !Incomplete` and only then populates `status.Sensors = approved.Sensors`. On a blocked verdict the *previous* effective sensor set stays in `c.sensors` — which matters because `safetyTrip()` and `reportSafetyWhileAuto()` iterate `c.sensors` even while the gate is blocked (`control.go:439-450, 576-610`). **Do not clear the effective sensor set on a blocked verdict.** Likewise, `applySensors` on an invalid `sensor_overrides` logs and *keeps the previous sensors* (`control.go:380-383`) — fail-closed, not fail-empty.

---

### Pattern 4: An explicit state struct plus a fixed, numbered `apply_tick` pipeline

**What:** Replace Go's nine interacting booleans/sentinels with one `ControlCore` struct whose fields are Rust enums and `Option`s, and implement `apply_tick` as a linear, commented, **numbered** pipeline whose order is copied from `control.go:753-856`.

**When:** Always. This is the highest-risk area of the port.

**State mapping (Go → Rust):**

| Go field | Rust | Why |
|-----------|------|-----|
| `autoActive` + `manualActive` (bool pair) | `bmc: BmcBelief { Unknown, Auto, Manual }` | The Go pair can be (false,false) after a failed `enterManual`; a 3-variant enum makes that a first-class state instead of an impossible-looking combination. `holdAuto`'s early return `if c.autoActive && !c.manualActive` becomes `if bmc == BmcBelief::Auto { return }`. |
| `fallbackActive` + `fallbackReason` | `fallback: Option<FallbackState { reason: String, good_ticks: u32 }>` | `reason` cannot exist without the flag. |
| `commandedPct` (`-1` sentinel) | `commanded_pct: Option<f64>` | Removes the `-1` arithmetic hazard; `None` means "unknown/unset", identical to Go. |
| `belowHold`, `goodTicks`, `consecutiveErr` | `u32` | Same semantics; `u32` prevents negative drift. |
| `gateEvaluated`, `gateDirty`, `lastGateEval` | `gate: GateState { evaluated: bool, dirty: bool, last_eval: Option<Instant> }` | With Pattern 5 the dirty/interval logic moves to the gate task; the tick only reads `latest()`. |
| `lastStatusWrite`, `lastStatusMode` | moved to `telemetry::status_file` | File I/O leaves the tick (Pattern 5). |
| `lastAutoSafety` | `last_auto_safety: Option<String>` | Same change-detection role. |

**The pipeline — order is behaviour, do not reorder:**

```rust
// control/tick.rs
pub async fn apply_tick(&mut self, cx: &Cancel) {
    // 0. Poll is done by the caller BEFORE this fn (Go: tick = poll + applyTick).
    //    poll() mutates sensor state OUTSIDE the decision path in Go
    //    (control.go:748-751) — keep it that way; it is what lets a slow probe
    //    not hold the decision lock.

    // 1. GATE. Nothing below may touch fan speed unless the verdict is Allowed.
    //    Go: control.go:766-781. On Blocked -> hold_auto + report_safety_while_auto
    //    + return. On Allowed and !manual -> enter_manual (on error: log + return,
    //    WITHOUT setting fallbackActive).
    // 2. SAFETY TRIP. Go: control.go:783-795. Runs even when gate == None.
    //    On trip and !fallback: set_auto_mode, manual=false, fallback=Some(reason),
    //    commanded_pct=None, good_ticks=0, fire on_fallback hook. Return.
    // 3. FALLBACK RECOVERY. Go: control.go:797-817. If safety_clear(): good_ticks++
    //    and at >= recover_good_ticks -> enter_manual (err => return), clear
    //    fallback + good_ticks + below_hold, fire on_recover hook. Else
    //    good_ticks = 0. Return either way.
    // 4. CURVE. Go: control.go:819-841. max-across-enabled-groups of
    //    curve::interpolate(group.curve, aggregate(group)). If NO group produced
    //    a reading: warn + return, holding the last commanded speed.
    // 5. RAMP. Go: control.go:844 + rampToward (control.go:861-885).
    // 6. COMMAND. Go: control.go:848-855. Only send when
    //    commanded_pct.is_none() || |new - current| >= min_change_pct.
    //    On ipmitool error: log, keep going, still update commanded_pct.
    self.publish_snapshot();  // store + try_send to fan-out; no blocking
}
```

**Four counter-reset asymmetries that are load-bearing and must be reproduced exactly:**

1. `hold_auto` (`control.go:419-432`) resets `manualActive`, `fallbackActive`, `fallbackReason`, `commandedPct`, `belowHold` — but **not** `goodTicks`. A gate-blocked period does not reset recovery progress.
2. Safety-trip engage (`control.go:786-792`) resets `commandedPct = -1` and `goodTicks = 0` — but **not** `belowHold`.
3. Fallback recovery (`control.go:807-811`) resets `goodTicks` and `belowHold` — and leaves `commandedPct` at `-1`, which means the **first manual tick after a recovery jumps straight to the curve target with no ramp** (`rampToward` short-circuits on `commandedPct < 0`, `control.go:863-866`). This is real, observable behaviour. Preserve it and write a test for it.
4. `enter_manual` failing mid-tick returns *without* touching `autoActive`/`manualActive` (`control.go:403-415`, callers at `control.go:776-780` and `control.go:803-806`), so `BmcBelief` stays `Unknown` and `hold_auto` will retry the auto command next tick.

**Trade-offs:** the struct is still large (it is a state machine), but it is *inspectable*: `Debug` + a `mode()` fn gives the UI and tests a single derived value. `safety.rs` and `ramp.rs` become pure functions over `&CoreView`, which is what makes table-driven transition tests cheap.

---

### Pattern 5: Lock-free snapshot + a channel fan-out (no sink ever runs on the tick)

**What:** `state::Store` is an `Arc<ArcSwap<Snapshot>>`. The tick is the only writer (`store(Arc::new(snap))`). Every reader — HTTP handlers, the status-file writer, future sinks — does `load_full()` and gets an immutable `Arc<Snapshot>` it can hold for as long as it likes. A **second**, bounded `mpsc<Arc<Snapshot>>` carries per-tick delivery to subscribers that must not miss a mode change.

**When:** Always. This replaces Go's `state.Store` (`sync.RWMutex`) + direct `sink.Publish(snap)` calls + in-tick `writeStatus` file I/O (`control.go:954-1001`).

**Why two channels and not one:** `ArcSwap` is a *latest-value* cell — a slow reader sees only the newest snapshot. That is exactly right for the HTTP UI, and wrong for the status file, whose Go throttle is "write if the mode changed, else at most every 10 s" (`control.go:965-967`). With a latest-value cell, two ticks with different modes could collapse and a mode change would be silently dropped from `status.json`. The `mpsc` preserves per-tick delivery; `try_send` guarantees the tick never blocks.

**Trade-offs:**
- *Pro:* readers are wait-free; a wedged HTTP handler can never slow a tick, and a slow tick can never tear a reader's view (each `Arc<Snapshot>` is internally consistent — the anti-pattern the Go docs call out, "deriving separate sensor models", becomes structurally impossible).
- *Pro:* `writeStatus` file I/O leaves the safety path entirely.
- *Con:* two mechanisms to keep in sync (one `AtomicU64` seq on the store covers it).
- *Con:* `try_send` can drop. Log it at `warn` with the seq; with a 1-second poll and a 1024-slot channel, drops mean the subscriber is genuinely stuck.

**Example:**
```rust
// state/store.rs
pub struct Store { latest: ArcSwap<Snapshot>, has: AtomicBool, seq: AtomicU64 }
impl Store {
    pub fn publish(&self, snap: Snapshot) { self.latest.store(Arc::new(snap)); self.has.store(true, Relaxed); self.seq.fetch_add(1, Relaxed); }
    pub fn latest(&self) -> Option<Arc<Snapshot>> { self.has.load(Relaxed).then(|| self.latest.load_full()) }
    pub fn seq(&self) -> u64 { self.seq.load(Relaxed) }
}

// control/tick.rs — the ONLY thing the tick does with outputs
fn publish_snapshot(&self) {
    let snap = Arc::new(self.build_snapshot());   // cheap; pure over self
    self.store.publish(Arc::clone(&snap));        // wait-free store
    if let Err(TrySendError::Full(_)) = self.fanout_tx.try_send(snap) {
        tracing::warn!(seq = self.store.seq(), "telemetry fan-out lagging; snapshot dropped");
    }
    // NOTE: no sink.publish(), no file write, no await. All of that is downstream.
}

// telemetry/fanout.rs — runs on the HTTP runtime, entirely off the tick
pub async fn run(mut rx: mpsc::Receiver<Arc<Snapshot>>, sinks: SinkSet, mut status: StatusWriter, cancel: CancellationToken) {
    loop {
        tokio::select! {
            biased;
            _ = cancel.cancelled() => { sinks.close_all().await; status.flush().await; break }
            Some(snap) = rx.recv() => {
                for s in sinks.iter() { s.publish(Arc::clone(&snap)); }  // sync, must not block
                status.maybe_write(&snap).await;                          // blocking I/O is fine here
            }
        }
    }
}
```

> **Snapshot parity.** `build_snapshot` must reproduce `control.go:904-952` field for field, including the `HasPWM: desired >= 0 && commanded >= 0` rule, the `Stale: staleTicks > 0` rule, and the group fallback where a group missing from `summary` is re-aggregated on the spot (`control.go:941-945`). The JSON field names are a **compatibility surface** (`status.json` is read by `dellfanctl status` and by operators' scripts) — every `json:"..."` tag must become an explicit `#[serde(rename = "...")]`.

---

### Pattern 6: A synchronous, dyn-safe `Sink` trait behind an explicit factory registry

**What:** `Sink` is a plain sync trait so `Box<dyn Sink>` works without `#[async_trait]`. `publish` takes `Arc<Snapshot>` and **must return immediately**. Concrete sinks own their own bounded queue + worker task. Registration is an explicit `Vec<Box<dyn SinkFactory>>` built in `app::build_sinks()` — not `inventory`/`linkme` life-before-main.

**When:** Always. This is the "plugin/drop-in boundary" requirement.

**Why sync and not async:** native `async fn` in traits is **not dyn-compatible** (the compiler rejects `Box<dyn Trait>` for a trait with an `async fn` method). `#[async_trait]` would work but boxes a future per call and — worse — *invites* `.await` inside `publish`, which is the one thing the contract forbids. A sync `publish` that only does `try_send` onto an internal channel is both dyn-safe and self-documenting.

**Why an explicit registry and not `inventory`:** this is a single static binary with no third-party sink crates. Life-before-main registration is a non-obvious initialisation mechanism that makes the set of active sinks un-auditable at the call site. One greppable `build_sinks()` function is better. Reserve `inventory` for the day out-of-tree sink crates become a real requirement.

**Example:**
```rust
// telemetry/mod.rs
pub trait Sink: Send + Sync + 'static {
    fn name(&self) -> &'static str;
    /// Hands over one completed tick. MUST return immediately: enqueue and
    /// return. Never do network or file I/O here.
    fn publish(&self, snap: Arc<Snapshot>);
    /// Flush and release. Called once, on shutdown or on policy reload.
    fn close(&self) -> Result<(), SinkError>;
}

pub trait SinkFactory: Send + Sync + 'static {
    /// Config key this factory answers to, e.g. "mqtt", "zabbix".
    fn key(&self) -> &'static str;
    fn build(&self, cfg: &model::Config, host: &str) -> Result<Option<Box<dyn Sink>>, SinkError>;
}

// app/mod.rs — the whole v1 registry
fn build_sinks(cfg: &model::Config, host: &str) -> SinkSet {
    let registry: Vec<Box<dyn SinkFactory>> = vec![
        // v1: intentionally empty. MQTT / Zabbix / Prometheus / StatsD
        // return here as one line each, without touching `control`.
    ];
    let mut out = Vec::new();
    for f in &registry {
        match f.build(cfg, host) {
            Ok(Some(s)) => out.push(Arc::from(s)),
            Ok(None) => {}                      // block present but disabled
            Err(e) => tracing::warn!(sink = f.key(), %e, "sink failed to start; continuing"),
        }
    }
    // The cutover-compat rule: a config block that is enabled but has no
    // registered factory warns and does NOT fail startup.
    for key in ["mqtt", "zabbix", "prometheus", "statsd"] {
        if cfg.exporter_enabled(key) && !registry.iter().any(|f| f.key() == key) {
            tracing::warn!(exporter = key,
                "exporter is enabled in config but not implemented in this build; ignoring");
        }
    }
    SinkSet::new(out)
}
```

> **Config-compat requirement.** `Config` must **not** use `#[serde(deny_unknown_fields)]`, and the `mqtt` / `zabbix` / `prometheus` / `statsd` sub-structs must keep the Go yaml key names via `#[serde(rename = "...")]` (or `rename_all = "snake_case"`). Go's `LegacyMQTT` detection (`model/config.go:297-301`) works by noticing a pre-v2 `mqtt:` block carrying keys the current schema does not define — that needs **two-phase parsing**: deserialize to a `Value`, inspect `mqtt` for unknown keys, then deserialize into `Config`. Preserve it, or an existing `config.yaml` with a legacy MQTT block will behave differently at cutover.

---

### Pattern 7: One bounded subprocess boundary (`execx`) with whole-tree kill

**What:** Every external command — `ipmitool sensor list`, `ipmitool sdr elist full`, `ipmitool raw …`, `smartctl --scan -j`, `smartctl -A -j -d <type> <dev>`, and `/bin/sh -c <hook>` — goes through one `execx::Runner` with a hard timeout, separate stdout/stderr capture, `kill_on_drop(true)` and `process_group(0)`.

**When:** Always.

**Timeouts to preserve exactly** (these are behaviour, not tuning):

| Call | Timeout | Source |
|------|---------|---------|
| Any `execx` command | 10 s default | `execx.go:18` |
| Notification hook | 10 s | `control.go:37` |
| Full hardware probe | `inventory.probe_timeout` or 90 s | `app.go:217` |
| `revertOnExit` | fresh 10 s context, **not** the cancelled parent | `control.go:476` |
| HTTP approve / rescan | 3 min | `webui/server.go:349, 361, 379, 390` |
| HTTP read-header / write / idle | 5 s / 30 s / 60 s | `webui/server.go:156-159` |

**Trade-offs:**
- *Pro:* one place to enforce timeouts, one place to fake for tests.
- *Pro:* `process_group(0)` fixes a real Go wart — `exec.CommandContext` kills only the direct child, so a `/bin/sh -c` hook that backgrounds a process orphans it. `ipmitool`/`smartctl` do not fork, so fan-control parity is unaffected.
- *Con:* `process_group` + `kill_on_drop` need `tokio::process` (Unix-only for the group), which is fine on `linux/amd64`.
- *Note:* `command-group` is deprecated in favour of `process-wrap`; `tokio::process::Command::process_group()` covers this case without an extra dependency.

**Bounded SMART fan-out — a deliberate, documented deviation:**
```rust
// control/poll.rs — Go fans out one goroutine per SMART sensor with no cap
// (control.go:531-547). Bound it; an unbounded fan-out on a 24-bay NAS means
// 24 concurrent smartctl processes every poll interval.
let sem = Arc::new(Semaphore::new(cfg.poll.max_parallel_smart.unwrap_or(8)));
let results = futures::stream::iter(smart_sensors.iter().map(|s| {
    let sem = Arc::clone(&sem);
    async move {
        let _permit = sem.acquire_owned().await;
        smart::read_temp(cx, bin, &s.device, &s.device_type).await
    }
}))
.buffer_unordered(MAX)
.collect::<Vec<_>>().await;
```
> **Flag for the roadmap.** Bounding concurrency changes *timing*, not semantics — a disk that misses the deadline still marks stale, which is the same outcome as today. But on a large array it could raise stale counts. Ship it behind a config knob defaulting to a value validated against real hardware, and capture a Go-vs-Rust stale-count comparison as part of the parity gate.

---

### Pattern 8: Fail-closed web exposure, validated at config load

**What:** `webui::exposure::validate(&cfg.webui)` is called from `model::Config::validate()` and returns `Err` when the bind address is non-loopback and TLS + username + password are not all configured. The daemon therefore refuses to start **before** touching hardware.

**When:** Always. Requirements: bind `127.0.0.1` by default; non-loopback without TLS + credentials refuses to start; TLS supports operator-supplied and auto-generated self-signed; username/password session cookie; bearer token and `?token=` removed outright; API reachable only through an authenticated session; CSRF + Origin/Referer on state-changing requests.

**Recommended pieces:**

| Concern | Choice | Why |
|---------|--------|-----|
| HTTP | `axum` | mature, `tower` middleware ecosystem, `State` extractor maps cleanly onto `Backend` |
| Templates | `askama` | compile-time checked; auto-escaping by default (Go's `html/template` also auto-escapes). A template referencing a missing view field fails the build instead of rendering empty at 3 a.m. |
| Static assets | `rust-embed` / `include_bytes!` | replaces `go:embed`; keeps the single static binary |
| TLS | `axum-server` + `rustls` with the **`ring`** provider | `aws-lc-rs` pulls a 68 MB vendored C tree and needs a C/C++ toolchain; `ring` is lighter for a static musl appliance binary. **Trade-off to record:** `ring` has been quieter on releases than `aws-lc-rs`; if post-quantum or faster patching matters more than build simplicity, switch — the code is one feature flag. |
| Self-signed cert | `rcgen` | generate at first start when TLS is on and no PEM is supplied; write with `0o600` |
| Sessions | `tower-sessions` + `MemoryStore` | single-process daemon, no DB needed. `with_secure(true)` when TLS is on, `SameSite=Lax`/`Strict`, `Expiry::OnInactivity` |
| Passwords | `argon2` | store a hash in `webui.password_hash`; accept a plaintext `webui.password` for config compatibility, hash it at load, and warn |
| CSRF | **hand-written `tower` middleware** | The crates are fragmented and version-pinned to older axum (`axum-csrf` → axum 0.7; `axum-csrf-sync-pattern` → axum 0.6, unmaintained). The requirement is specific enough that ~80 lines is more durable: validate `Sec-Fetch-Site` / `Origin` / `Referer` against the request's own origin on every non-safe method, **plus** a session-bound synchronizer token in every form and `X-CSRF-Token` header. Belt and braces, because the threat is a privileged fan-policy write. |

**Example:**
```rust
// webui/exposure.rs — called from Config::validate()
pub fn validate(ui: &model::WebUi) -> Result<(), ExposureError> {
    if !ui.enabled { return Ok(()); }
    let loopback = ui.listen_addr.parse::<SocketAddr>()
        .map(|a| a.ip().is_loopback())
        .unwrap_or(false);          // hostnames fail closed -> treated as exposed
    if loopback { return Ok(()); }  // loopback: TLS + creds optional
    if !ui.tls.enabled { return Err(ExposureError::TlsRequired(ui.listen_addr.clone())); }
    if ui.username.is_empty() || ui.password_hash.is_empty() {
        return Err(ExposureError::CredentialsRequired(ui.listen_addr.clone()));
    }
    Ok(())
}
```

**Route posture.** The Go router (`webui/server.go:118-144`) exposes HTML pages *and* `/api/*`. The requirement is that the API is unreachable except through an authenticated web UI session — so keep the `/api/*` routes (the UI's own JS uses them) but put **every** route behind the session layer, add `Cache-Control: no-store` on API responses, and delete `requireToken` / `?token=` / `Authorization: Bearer` entirely. No deprecation path.

**One in-scope default change:** `prometheus.listen_addr` currently defaults to `0.0.0.0:9836` (`model/io.go:40-46`). Even though exporters are out of scope for v1, the *default* should move to loopback now, since the config struct still ships.

---

## Data Flow

### Direction rules (the whole architecture in three lines)

1. **Reads flow one way, outward:** hardware → `execx` → `ipmi`/`smart` → `discover` → `inventory` (candidate) → `gate` (verdict) → `control` (state) → `state::Store` (`ArcSwap<Snapshot>`) → {`webui`, status writer, sinks}.
2. **Commands flow one way, inward, through exactly one channel:** `webui`/`cli` → `app` → `mpsc<ControlCommand>` → `control`, drained at a tick boundary. Nothing flows back out of that channel.
3. **Nothing crosses sideways.** `control` never imports `webui`, `telemetry`, or `app`. `webui` never imports `control`. The only shared mutable cells are `state::Store` (one writer) and `ArcSwap<Config>` (one writer, `app`).

### Request Flow — the control tick

```text
tokio::time::interval (MissedTickBehavior::Delay)
    ↓
drain mpsc<ControlCommand>        ← policy reload / invalidate gate / swap sinks
    ↓
poll()                            ← 1× ipmitool sensor list (batched)
    │                               N× smartctl -A -j  (Semaphore-bounded)
    │                               writes SensorState { ema, last_raw, stale_ticks }
    ↓
read gate.latest()  (ArcSwap<GateVerdict>, wait-free, NEVER awaits a probe)
    ├─ Blocked ──► hold_auto ──► report_safety_while_auto ──► publish ──► END
    └─ Allowed ──► (if !manual) enter_manual(ManualPermit)
                       │ error ──► log ──► publish ──► END
    ↓
safety_trip()          ← pure over &SensorStates
    ├─ Some(reason) ──► (if !fallback) set_auto_mode + fallback=Some + hooks ──► publish ──► END
    └─ None
    ↓
if fallback.is_some()
    ├─ safety_clear() ──► good_ticks++ ──► (>= recover_good_ticks) enter_manual + clear + on_recover hook
    └─ else good_ticks = 0
    ──► publish ──► END
    ↓
aggregate per enabled group (avg/max/min over EMA)
    → curve::interpolate → max across groups
    ├─ no group produced a reading ──► warn, hold last commanded speed ──► publish ──► END
    ↓
clamp to [min_fan_pct, max_fan_pct] → ramp_toward (step limits + ramp-down hold)
    ↓
if |Δ| >= min_change_pct or commanded is None → ipmi::set_fan_percent(ManualPermit)
    ↓
publish_snapshot()   ──► state::Store.publish  (wait-free)
                      └─► fanout_tx.try_send    (never blocks)
```

### Request Flow — an operator approves an inventory in the web UI

```text
Browser (session cookie + CSRF token + Origin: https://host)
    ↓
axum: SessionLayer → CsrfLayer → handler POST /inventory/approve
    ↓
webui::Backend::approve(by = "webui")
    ↓
gate::AppGate::approve_single_flight(cx)      ← ONE probe at a time; concurrent
    │                                            approve/rescan/tick all await the
    │                                            same in-flight probe (Go serialises
    │                                            on gateMu; this is the same guarantee
    │                                            without a lock held across the tick)
    ├─ discover::Probe (probe_timeout / 90 s)
    ├─ inventory::Approve(approved, candidate, now, by, host)
    └─ inventory::Save(path, next)   (temp + chmod 0600 + rename)
    ↓
cmd_tx.try_send(ControlCommand::InvalidateGate)
    ↓
next tick: gate verdict is stale → gate task re-probes → Allowed → enter_manual
```

### State Management

```text
                       ┌──────────────────────────────┐
                       │  state::Store                │
                       │   ArcSwap<Snapshot>          │  ONE writer: the tick
                       │   AtomicU64 seq              │  N wait-free readers
                       └──────┬───────────────┬───────┘
                              │ load_full()   │ load_full()
                              ▼               ▼
                    webui handlers      telemetry fan-out
                    (render / JSON)     (status file, future sinks)

  ArcSwap<Config>        ── app writes on save_policy; webui + control read
  ArcSwap<GateVerdict>   ── gate task writes; tick + webui read
  ControlCore            ── owned by the control thread; NO lock, NO sharing
  mpsc<ControlCommand>   ── webui/cli → tick boundary
  mpsc<Arc<Snapshot>>    ── tick → fan-out (try_send only)
  CancellationToken      ── shared by both runtimes; single shutdown source
```

### Key Data Flows

1. **Hardware → verdict (the gate).** `discover::Probe` shells out to `ipmitool sensor list`, `ipmitool sdr elist full`, `smartctl --scan -j`, then one `smartctl -a -j` per device. It produces a *candidate* inventory plus a `ProbeReport` whose `IncompleteReasons()` distinguish "hardware changed" from "we could not see everything". `inventory::Diff` compares by `Sensor::Identity()` (`smart:device:type` or `ipmi:name:occurrence`) and classifies Added / Missing / Replaced (model or serial changed) / Reclassified (class changed) / Changed (name, entity, thresholds) / Incomplete. `OK = Approved && !Pending && !Incomplete`. **This is the fail-closed hinge; nothing downstream may soften it.**

2. **Verdict → control state.** On `Allowed`, the effective sensor set is `approved.Sensors` with `SensorOverrides` applied, then `ResolveGroups` (classes ∪ regex ∪ explicit ids, inventory order, disabled skipped) and `MarkRequired` (enabled-group members and all `fan_rpm` sensors, unless overridden). Smoothing state is preserved by sensor ID across re-resolution (`control.go:390-397`) — a re-probe must not reset EMAs.

3. **Control state → snapshot.** One immutable `Snapshot` per tick, containing mode + reason, desired/commanded PWM, per-sensor EMA/raw/stale, per-group aggregate + curve output, and the full `GateStatus` (including drift counts and human-readable lines). Every consumer reads *this*; no consumer re-derives the sensor model.

4. **Snapshot → outputs.** `state::Store` for the UI; `mpsc` to the fan-out task, which calls `Sink::publish(Arc<Snapshot>)` on each registered sink and runs the throttled atomic `status.json` write. Sinks must be able to receive the same `Arc` without cloning the payload.

5. **Operator input → control state.** Exactly one path: `Backend::save_policy` validates (including exposure), writes `config.yaml` atomically, swaps `ArcSwap<Config>`, and sends `ControlCommand::Reconfigure`. The tick applies it at the next boundary, preserving EMA state and marking the gate dirty so membership changes take effect immediately.

---

## Concurrency Model — tokio tasks vs OS threads

**Verdict: one dedicated OS thread for the control loop (owning a `current_thread` runtime), one `multi_thread` runtime for HTTP + fan-out, one shared `CancellationToken`.**

| Work | Where it runs | Why |
|------|---------------|-----|
| Tick: poll, decide, command | **Dedicated OS thread**, private `current_thread` runtime | The safety-critical path. Isolation means HTTP load cannot delay a tick. `tokio::process::Command::spawn()` is a synchronous fork/exec — on a shared runtime it would block a worker; here it only blocks the loop. |
| SMART probes (N per tick) | Tasks on the control runtime, `Semaphore`-bounded, `buffer_unordered` | Real concurrency is needed (each is a separate subprocess, 10 s timeout). Bounded so a 24-bay array cannot spawn 24 processes per interval. |
| Gate probe (up to 90 s) | **A task, not the tick.** Publishes `ArcSwap<GateVerdict>`; the tick reads it wait-free | In Go the tick *awaits* the probe while holding `c.mu` (`control.go:766-769` → `app.go:142-146`). That is the biggest latency hazard in the system. Splitting it means a tick never blocks on a probe; a stale/absent verdict means **hold auto** — fail closed. |
| HTTP server, TLS, sessions, templates | `multi_thread` runtime on the main thread | Needs real parallelism for concurrent browsers; nothing here is safety-critical. |
| Status-file write, sink publish | Fan-out task on the HTTP runtime (or its own) | Blocking file I/O must never be on the tick. |
| Notification hooks (`/bin/sh -c`) | `tokio::spawn` into a `JoinSet` owned by the control thread | Mirrors `hookWG` (`control.go:721-734`). Shutdown joins the set, so the process does not exit under a running hook. Each hook is bounded at 10 s, so the join cannot hang. |
| Signals (SIGINT/SIGTERM) | `tokio::signal` on the main runtime → `CancellationToken::cancel()` | One shutdown source for both runtimes. |

### What blocks the tick (and what must never)

**Legitimately blocking, in order of magnitude:**
1. One batched `ipmitool sensor list` — the tick's core job, up to 10 s.
2. Bounded `smartctl` fan-out — up to 10 s × (ceil(N / max_parallel)).
3. On mode transitions only: `ipmitool raw` for manual/auto mode, and one `ipmitool raw` **per zone** for a speed change (default 1 zone, older boards up to 6 — `ipmi.go:154-167`).

**Must never block the tick — and how the design guarantees it:**

| Hazard | Guarantee |
|--------|-----------|
| Gate probe (≤ 90 s) | Tick reads `ArcSwap<GateVerdict>`; never awaits a probe. |
| Sink publish (network) | `Sink::publish` is sync and documented as enqueue-only; the tick only does `try_send`. |
| Status-file write (temp + rename) | Moved to the fan-out task. |
| Policy reload from the UI | `try_send` on a bounded channel; drained at the tick boundary. |
| Notification hooks | `tokio::spawn` into a `JoinSet`. |
| A wedged HTTP handler | Different runtime, different thread. |
| Mutex contention | There is no mutex on the control path. |

**Rust-specific hazards to design around:**
- Never hold a `std::sync::MutexGuard` across `.await` — it is `!Send` and `tokio::spawn` will reject the future. If you find yourself wanting one, you are re-creating Go's `c.mu`; use a command channel instead.
- `tokio::time::interval` defaults to `MissedTickBehavior::Burst`. Go's `time.Ticker` drops. **Set `Delay`.**
- `tokio::process` requires `rt` + `process` features and installs a SIGCHLD handler on its runtime; a second runtime is fine, but every subprocess must be spawned from inside the runtime that will reap it.
- `spawn_blocking` is for *bounded* blocking work and occupies a blocking-pool thread for its duration; it cannot be aborted and runtime shutdown waits for it. Do not use it for the tick or for long-lived workers — the dedicated thread is the right tool.
- Do not `select!` around the tick *body*: cancellation must be able to kill in-flight subprocesses (Go passes `ctx` into `poll`) but must not abandon a half-applied tick.

---

## Suggested Build Order

Ordered by dependency, not by convenience. Each phase has an explicit exit gate that is checkable without hardware where possible.

### Phase 0 — Golden capture (do this FIRST, while the Go binary and the hardware still exist)

**Not code.** Capture, from the real target host, into `fixtures/go-golden/`:
- `dellfanctl discover` stdout and the generated default policy
- `dellfanctl inventory status` output + exit code, for both a clean and a drifted inventory
- `dellfanctl status` output (the full `status.json` shape)
- raw `ipmitool sensor list` and `ipmitool sdr elist full` text
- raw `smartctl --scan -j`, `-a -j`, `-A -j` output for at least one PERC-backed disk
- a real `config.yaml` and `inventory.yaml`

**Why first:** this is the only parity evidence that cannot be regenerated later. If the Go binary is retired or the hardware changes before capture, the port loses its oracle. **Schedule risk — flag it in the roadmap.**

### Phase 1 — Domain + persistence (`model`, `inventory`, `state`, `curve`)

Depends on: nothing. Unblocks everything.
- `model`: types, `GoDuration`, `validate()`, `ResolveGroups`, `MarkRequired`, `ApplyOverrides`, atomic save, legacy `mqtt:`/`sensors:` detection.
- `inventory`: `Diff`, `Approve`, `ApprovalReport`, load/save.
- `state`: `Snapshot`/`GateStatus`/`Mode` with exact JSON field names; `Store` over `ArcSwap`.
- `curve`: port verbatim.

**Exit gate:** the shipped `config.example.yaml` and a captured real `config.yaml` load unchanged; a captured `inventory.yaml` round-trips with an identical `Diff`; `Snapshot` serializes byte-compatibly with a captured `status.json`.

### Phase 2 — Hardware read path (`execx`, `ipmi`, `smart`, `classify`, `discover`)

Depends on: Phase 1.
- `execx` + `Runner` trait + the test fake.
- `ipmi` / `smart` parsers against the Phase 0 fixtures.
- `classify` ported verbatim.
- `discover::probe_sensors` — one implementation, as in Go, so `Probe` and any config-generating path cannot disagree.

**Exit gate:** `discover::Probe` run against the Phase 0 fixtures yields the **same sensor IDs, names, classes, occurrences, thresholds and `MinRPM`** as the Go binary, and the same `IncompleteReasons()` for a simulated `smartctl` failure.

### Phase 3 — Safety core (`control`) — highest risk, most time

Depends on: Phases 1–2. **Must not** depend on `app`, `webui`, `gate`'s implementation, or `telemetry`.
- `ControlCore` state struct (Pattern 4 mapping).
- `poll`, `safety` (pure), `ramp` (pure), `snapshot`, `tick` pipeline, `hooks`.
- Tests driven through `execx::fake`, not a BMC.

**Exit gate:** a table-driven test covering **every** `apply_tick` branch — gate-blocked, gate-allowed-but-`enter_manual`-fails, safety-trip, fallback-recover with `recover_good_ticks` hysteresis, `safety_clear` hysteresis margin, ramp-up step limit, ramp-down hold, "no group produced a reading", `min_change_pct` suppression, dry-run — with the four counter-reset asymmetries asserted explicitly. Plus a golden comparison of tick outputs against captured Go behaviour.

> **This phase should be planned with the most slack and reviewed independently.** It is the 1,003-line coupled state machine the Go docs already flag as the fragile area, and there is no hardware test harness to catch a regression.

### Phase 4 — Gate + composition + shutdown (`gate`, `app`, runtime)

Depends on: Phase 3.
- `Gate` trait, `GateVerdict`, `ApprovedSensors`, `ManualPermit`.
- `AppGate`: single-flight probe → diff → verdict, published to `ArcSwap`.
- `app::run`: two runtimes, `CancellationToken`, the command channel, shutdown ordering (`revert_on_exit` before HTTP drain).

**Exit gate:** on a host with no approved inventory, the daemon starts, stays in `auto_pending`, publishes snapshots, and does **not** issue a manual-mode command (assert via `execx::fake`). On SIGTERM it returns the iDRAC to automatic. This is the Core Value smoke test.

### Phase 5 — CLI parity (`cli`)

Depends on: Phase 4.
- `discover`, `inventory status|approve`, `migrate`, `status`, `revert`, `set-speed --yes`, `install-service`, `run`, `version`.
- Match flags, stdout text, and **exit codes** (`inventory status` exits 2 when pending; unknown verb exits 2; errors exit 1).

**Exit gate:** scripted diff of CLI output and exit codes against the Phase 0 goldens.

### Phase 6 — Web UI (`webui`)

Depends on: Phase 4 (needs the command channel and the shutdown path). **Do not start before Phase 4**, because the UI can trigger approvals that change gate state.
- axum router + askama views + embedded assets (port the five pages: dashboard, hardware, inventory, groups, reporting).
- TLS (operator PEM or `rcgen` self-signed), `tower-sessions`, Argon2 credentials, CSRF middleware, `exposure::validate`.

**Exit gate:** every route returns 401/403 unauthenticated; `?token=` and `Authorization: Bearer` are gone; a non-loopback bind without TLS + credentials makes `dellfanctl run` refuse to start *before* any IPMI call; a cross-origin POST to `/inventory/approve` is rejected.

### Phase 7 — Sink boundary + packaging (`telemetry`, deploy)

Depends on: Phases 4 and 6.
- `Sink` / `SinkFactory` / registry / fan-out task / `StatusWriter`. **Zero concrete sinks.**
- systemd unit, Dockerfile, TrueNAS catalog entry, `install.sh`, release workflow with checksums.
- Static `linux/amd64` binary.

**Exit gate:** a `config.yaml` with `mqtt.enabled: true`, `zabbix.enabled: true`, `prometheus.enabled: true`, `statsd.enabled: true` starts, warns once per exporter, and controls fans normally. `status.json` is still written on the same throttle. Binary is static; image builds.

### Phase 8 — Follow-on milestone: concrete sinks

`prometheus`, `statsd`, `mqtt` (`rumqttc` covers both 3.1.1 and 5 — the reason the port exists), `zabbix`. Each is a `SinkFactory` impl plus a config struct. **No change to `control`, `state`, or `app`.** That is the test of whether the boundary was drawn correctly.

### Dependency implications worth stating explicitly

- `control` must stay importable without `app`/`webui`/`telemetry`. If a phase needs to reach across, the boundary is wrong — fix it rather than adding a `pub` escape hatch.
- The `ManualPermit` type must land **with** Phase 3, not later. Retrofitting it after `ipmi` has call sites is a rewrite.
- Phase 6 (web UI) and Phase 3 (safety core) should not be developed in parallel by different people: the UI's `Backend` surface and the control command set are coupled.
- `telemetry`'s fan-out channel changes what the tick does, so it must land before any exporter work — but after the control loop is stable, so the change is reviewable in isolation.
- `GoDuration` must be a hand-written parser in Phase 1, not a `humantime` wrapper. See Anti-Pattern 6.

---

## Scaling Considerations

This is a single-host appliance daemon with (typically) one operator. The scaling axis is **sensor count and disk count**, not users. Do not design for 1M users.

| Concern | 8 disks / ~20 sensors | 24 disks / ~50 sensors | 100+ sensors (large JBOD) |
|---------|----------------------|------------------------|---------------------------|
| Tick duration | ~1–2 s dominated by one `ipmitool sensor list` | ~3–6 s; SMART fan-out dominates | May exceed `poll_interval` → ticks are skipped (`MissedTickBehavior::Delay`), fan speed updates get coarser |
| SMART fan-out | `max_parallel_smart: 8` covers it in one wave | 3 waves; raise the cap or accept a longer tick | Cap matters a lot; consider caching per-disk reads at a lower rate than the IPMI poll |
| Gate probe | ~5–15 s | ~15–40 s (one `smartctl -a` per disk) | Approaches the 90 s `probe_timeout`; the timeout becomes a real `Incomplete` source and the gate fails closed more often |
| Snapshot size | Trivial | Small | Prometheus label cardinality and `status.json` size grow; cap or aggregate |
| HTTP | One operator | One operator | Irrelevant — no multi-tenant path exists by design |

### Scaling Priorities

1. **First bottleneck: tick duration vs `poll_interval`.** With many disks, one slow `smartctl` (spun-down disk, up to 10 s) stretches the tick. Mitigations in order: raise `max_parallel_smart`; read SMART disks at a lower cadence than IPMI sensors; instrument tick duration against `poll_interval` and warn when it exceeds 80 %.
2. **Second bottleneck: gate probe duration.** It is the slowest thing in the system and it runs on the verify interval (default 15 min) plus every approval/rescan. It is already off the tick (Pattern 5), so it only affects *how quickly* an approval takes effect — not safety. If it starts hitting `probe_timeout`, the gate fails closed, which is correct but annoying: surface probe duration in `GateStatus` so the operator sees why.
3. **Third: status/config file writes.** A read-only or full filesystem makes `status.json` fail. The fan-out task logs and continues; the control loop is unaffected. This is already an improvement over Go, where the write happened inside `c.mu`.

> **Do not** optimise the HTTP path, add caching layers, or introduce a database. None of it is on a critical path.

---

## Anti-Patterns

### Anti-Pattern 1: Holding a mutex across `.await` in the control path

**What people do:** Port `Controller.mu` literally as `Arc<Mutex<ControlCore>>` and lock it in `apply_tick`.
**Why it's wrong:** `std::sync::MutexGuard` is `!Send`, so `tokio::spawn` rejects the future; "fixing" it with `parking_lot` or `tokio::sync::Mutex` re-creates Go's exact hazard — a lock held across a 90 s hardware probe, with a second lock (`gateMu`) acquired in the opposite order by `Approve`. The Go source carries a comment about precisely this deadlock (`app.go:233-235`).
**Do this instead:** `ControlCore` is owned by the control thread. Cross-thread changes are `ControlCommand`s on a bounded `mpsc`, drained at the tick boundary (Pattern 2).

### Anti-Pattern 2: Awaiting the gate probe inside the tick

**What people do:** `let verdict = self.gate.evaluate(cx).await;` as the first line of `apply_tick`, mirroring `control.go:766-769`.
**Why it's wrong:** A probe is up to 90 s of subprocess work. The tick stalls, `status.json` and the UI freeze, and the operator sees a hung daemon instead of a pending-approval state. Go accepts this because `c.mu` has to be held anyway; Rust does not have to.
**Do this instead:** The gate runs as its own single-flight task publishing `ArcSwap<GateVerdict>`. The tick reads it wait-free. Absent or stale verdict ⇒ **hold auto** (fail closed).

### Anti-Pattern 3: `Result` at the gate boundary

**What people do:** `trait Gate { async fn evaluate(&self) -> Result<GateVerdict, GateError>; }` and then `if let Ok(v) = ... { ... }` in the tick, mirroring Go's `status, err := c.gate.Evaluate(ctx)`.
**Why it's wrong:** Go converts the error to `Incomplete` at `control.go:329-336`, but a Rust `Result` reintroduces the "someone forgot the `Err` arm" hole — and in this system the default arm is `unwrap_or(Allowed)`.
**Do this instead:** `evaluate` returns `GateVerdict` and nothing else. The implementation maps every failure to `Blocked`. Add a `#[must_use]` on `GateVerdict` and a unit test asserting that a probe returning `Err` internally produces `Blocked`.

### Anti-Pattern 4: Calling sinks synchronously from the tick

**What people do:** `for s in &self.sinks { s.publish(snap.clone()).await; }` inside `apply_tick`.
**Why it's wrong:** A broker that is slow to accept a TCP connection stalls the fan controller. Go's contract says "must return immediately; buffer internally" (`reporting.go:14-23`) — the port must keep that contract, not weaken it with `async`.
**Do this instead:** `Sink::publish` is **sync** and enqueue-only; the tick only does `try_send` on the fan-out channel (Patterns 5–6).

### Anti-Pattern 5: Re-deriving the sensor model in a consumer

**What people do:** The web UI re-runs discovery, or a Prometheus sink walks `config.Sensors`, instead of reading `state::Store`.
**Why it's wrong:** UI, metrics and alerts can disagree about what hardware exists — the exact anti-pattern the Go architecture docs call out.
**Do this instead:** Every consumer takes `Arc<Snapshot>` from `state::Store` or the fan-out channel. `webui` must not import `discover`.

### Anti-Pattern 6: Using `humantime` for the Go duration fields

**What people do:** `#[serde(with = "humantime_serde")] poll_interval: Duration`.
**Why it's wrong:** The grammars differ in both directions. Go's `time.ParseDuration` accepts `[-+]?([0-9]*(\.[0-9]*)?[a-z]+)+` with units `ns|us|µs|ms|s|m|h` plus a bare-`"0"` special case; `humantime` has no signed durations (`std::time::Duration` is unsigned), and its unit set is a *superset* (`d`, `w`, `M` = 30.44 days, `y` = 365.25 days) — so `humantime` would silently accept a config Go rejects, and reject a negative one Go accepts. Fractional support also landed only in humantime 2.3.0. Config compatibility at cutover is a hard requirement, so the parser must match Go's grammar exactly.
**Do this instead:** A hand-written `GoDuration` newtype in `model/duration.rs` (~60 lines, a direct transliteration of `parseDuration`), with a test table covering `5s`, `15m`, `1h30m`, `1.5s`, `300ms`, `0`, `-1s`, and the rejection cases. Keep `humantime` only for *log formatting*.

### Anti-Pattern 7: `deny_unknown_fields` / default serde field naming on `Config`

**What people do:** Add `#[serde(deny_unknown_fields)]` for "safety", or rely on Rust's default snake_case field names without checking Go's yaml tags.
**Why it's wrong:** `deny_unknown_fields` makes an existing `config.yaml` with a legacy `mqtt:` block fail to load — breaking the cutover requirement. Go's tags are snake_case but not uniformly (`ipmi_name`, `device_type`, `warn_c`, `crit_c`, `min_rpm`, `sensor_ids`, `temp_c`, `fan_pct`, `max_step_up_pct`, …) and `Sensors`/`LegacySensors`/`LegacyMQTT` are `yaml:"-"`. `Option<f64>` fields for `warn_c`/`crit_c`/`min_rpm` must distinguish "absent" from `0.0` (Go uses pointers for exactly this in `SensorOverride`).
**Do this instead:** explicit `#[serde(rename = "...")]` on every field, `#[serde(default)]` where Go's zero value is the default, `skip_serializing` for the `yaml:"-"` fields, and a golden round-trip test against a captured real `config.yaml`.

### Anti-Pattern 8: `expect()` / `unwrap()` anywhere in `control`, `ipmi`, `smart`, `gate`

**What people do:** `let rows = parse(&out).expect("ipmitool output");`
**Why it's wrong:** A firmware output change becomes a panic that kills the fan controller mid-manual-mode. Go's failure mode is a returned error that marks the sensor stale and, eventually, trips the fallback.
**Do this instead:** every hardware read returns `Result`; the tick maps any error to `mark_stale`; the gate maps any error to `Blocked`. Add `#![deny(clippy::unwrap_used, clippy::expect_used, clippy::panic)]` at the `control`/`gate`/`ipmi`/`smart` module level, with a documented `#[allow]` only in tests.

### Anti-Pattern 9: Letting the UI recompute `Mode`

**What people do:** The dashboard derives "manual / fallback / pending" from sensor values or from `snapshot.fallback` + `snapshot.gate.ok`.
**Why it's wrong:** Go's `mode()` (`control.go:888-901`) has a specific precedence — `Incomplete` > `Pending` > `Fallback` > `Manual` > `Starting`. Any re-derivation will diverge.
**Do this instead:** `snapshot.mode` is authoritative and already computed by the tick. The UI maps it to a label and a CSS class (Go's `modeLabel` / `modeClass` template funcs become askama filters).

### Anti-Pattern 10: Unbounded subprocess fan-out

**What people do:** `join_all(smart_sensors.map(|s| smart::read_temp(...)))` — one task per disk, no cap, mirroring Go's unbounded goroutines.
**Why it's wrong:** On a 24-bay NAS that is 24 `smartctl` processes every poll interval, competing with the tick for CPU and I/O and stretching tick duration past `poll_interval`.
**Do this instead:** `Semaphore` + `buffer_unordered` with a configurable cap (Pattern 7).

### Anti-Pattern 11: `MissedTickBehavior::Burst`

**What people do:** `tokio::time::interval(poll_interval)` and move on.
**Why it's wrong:** The default is `Burst`. After one slow tick, the next loop iteration fires a burst of catch-up ticks — each of which can issue `ipmitool raw` fan-speed commands. Go's `time.Ticker` drops missed ticks.
**Do this instead:** `interval.set_missed_tick_behavior(MissedTickBehavior::Delay)` and a test that asserts the tick count after a deliberately over-long tick.

---

## Integration Points

### External Services

| Service | Integration Pattern | Notes |
|---------|---------------------|-------|
| `ipmitool` | subprocess via `execx`; one batched `sensor list` per tick, `sdr elist full` only during discovery | Parsing is the fragile part: vendor firmware and locale variation. Keep parsers pure, fail to "no reading" (→ stale) rather than erroring out, and keep the Phase 0 fixtures. `SetFanPercent` issues **one command per zone** — default `["0xff"]`, older boards up to 6. |
| `smartctl` | subprocess via `execx`; JSON (`-j`) so ATA/SCSI/NVMe normalise to `temperature.current` | Non-zero exit is tolerated when JSON parses (any SMART status bit sets it) — `smart.go:67-70, 88-90`. Preserve: only "no output at all" is an error. `-A` on the hot path, `-a` for discovery. |
| iDRAC / BMC | via `ipmitool raw` with the configurable `DellRaw` byte sequences | The command bytes are **configuration**, not constants (`model/config.go:156-173`), because generations differ. `SetAutoMode` is idempotent and always safe; `SetManualMode` / `SetFanPercent` require a `ManualPermit`. |
| `/bin/sh -c` hooks | subprocess via `execx`, async, 10 s bounded, env `DELLFANCTL_EVENT/REASON/NODE/TIME` | Runs in **dry-run too** (deliberate, `control.go:695-700`). Use `process_group(0)` so a hook that backgrounds a child does not orphan it. A writable policy file is arbitrary command execution as the daemon user — keep config `0o600` and document the trust boundary. |
| `status.json` | fan-out task, atomic temp + rename, `0o644` | Throttle: write if `mode` changed, else at most every 10 s. Field names are a compatibility surface. |
| systemd / Docker / TrueNAS | packaging only | Defaults are duplicated across `install.sh`, the systemd example, the Docker/TrueNAS catalog and application defaults. Generate from one source or add a consistency check. |
| MQTT / Zabbix / Prometheus / StatsD | **deferred to a follow-on milestone**; v1 parses the config blocks and warns | `rumqttc` covers both MQTT 3.1.1 and 5 — the reason the port exists. The hand-rolled Go MQTT client has a known PINGRESP/QoS-1 ordering bug; do not port it, and do not carry the bug forward. |

### Internal Boundaries

| Boundary | Communication | Notes |
|----------|---------------|-------|
| `control` ↔ `gate` | `Gate` trait; tick reads `ArcSwap<GateVerdict>` (wait-free) | **One direction only.** `control` never triggers a probe. |
| `control` ↔ `app` | `mpsc<ControlCommand>`, `try_send`, drained at tick boundary | Bounded channel; a wedged control thread must not block HTTP handlers. |
| `control` ↔ `state` | `Store::publish(Arc<Snapshot>)` | `control` is the **only** writer. |
| `control` ↔ `telemetry` | `mpsc<Arc<Snapshot>>`, `try_send` | `control` never names a concrete sink. |
| `control` ↔ `execx` | `Runner` trait | The only seam that lets `control` be tested without a BMC. |
| `webui` ↔ `app` | `Backend` trait (narrow, as in Go) | `webui` must not import `control`, `discover`, or `gate`'s impl. |
| `webui` ↔ `state` | `Store::latest()` → `Arc<Snapshot>` | Read-only. |
| `app` ↔ `gate` | `AppGate` (probe + diff), single-flight | Concurrent approve / rescan / verify all await one in-flight probe — the same serialisation `gateMu` gives Go, without a lock on the tick. |
| `app` ↔ `webui` | owns the server handle; `exposure::validate` at config load | Bind validation happens before hardware is touched. |

---

## Open Questions for the Roadmap

1. **Is a fake-binary `execx` test harness in scope?** The operator declined an "`ipmitool`/`smartctl` test harness" — read narrowly, that means *no automated validation against real hardware*. A scripted fake at the `Runner` seam is a different thing and is the only way to get automated coverage on `control`, the highest-risk module. **Recommend the roadmap re-decide explicitly**; the alternative is zero automated tests on the safety path.
2. **`ring` vs `aws-lc-rs` for rustls.** `ring` is lighter to build for a static musl appliance binary; `aws-lc-rs` is more actively maintained and supports post-quantum. Recommend `ring` for v1 with a one-feature-flag switch, and record the tradeoff.
3. **Gate probe cadence vs `verify_interval`.** Moving the probe off the tick changes *when* the first snapshot appears (immediately, in `starting`/`auto_pending`, instead of after a blocking probe). Confirm this is acceptable — it is strictly safer and better UX, but it is an observable difference from Go.
4. **`max_parallel_smart` default.** Needs a real-hardware parity check against Go's unbounded fan-out before it is fixed.
5. **Credential storage.** `webui.password_hash` (Argon2) is better than plaintext; accepting plaintext for config compatibility and hashing at load with a warning is the pragmatic path. Confirm with the operator.
6. **Golden-capture timing.** Phase 0 must complete while the Go binary and the target hardware are both available. This is a schedule dependency, not a technical one.

---

## Sources

**Derived from this repository (HIGH confidence — direct source reading):**
- `internal/control/control.go` (1,003 lines) — state fields, `applyTick` ordering, counter-reset asymmetries, `mode()`, `snapshot()`, `writeStatus` throttle, hook handling, `runHookAsync`
- `internal/state/state.go` — `Snapshot`, `GateStatus`, `Mode`, `Store`
- `internal/app/app.go` — `Evaluate`, `Approve` lock-ordering comment, `SavePolicy`, `buildSinks`, `autoMigrate`
- `internal/model/{config,policy,io}.go` — yaml tags, `Duration`, validation, `ResolveGroups`, `MarkRequired`, `ApplyOverrides`
- `internal/inventory/inventory.go` — `Diff`, `Approve`, `ApprovalReport`, atomic save
- `internal/webui/server.go` — router, `Backend`, bearer/`?token=` auth, HTTP timeouts, form handlers
- `internal/execx/execx.go`, `internal/ipmi/ipmi.go`, `internal/smart/smart.go`, `internal/discover/probe.go`, `internal/reporting/reporting.go`, `cmd/dellfanctl/main.go`
- `.planning/PROJECT.md`, `.planning/codebase/{ARCHITECTURE,CONCERNS,STACK}.md`

**Rust ecosystem (MEDIUM confidence — docs.rs / crates.io cross-checked, 2026-12-11):**
- `arc-swap` 1.9.5 — lock-free read-mostly `Arc` cell; `load`/`load_full` are wait-free, writers lock-free, exact RAII reclamation. <https://docs.rs/arc-swap/latest/arc_swap/> · <https://crates.io/crates/arc-swap>
- `tokio` — `spawn_blocking` is for bounded blocking work and cannot be aborted; dedicated threads for long-lived work. `tokio::process::Command::spawn()` is synchronous fork/exec; `kill_on_drop(bool)` and `process_group(i32)`. `tokio::time::interval` `MissedTickBehavior` defaults to `Burst`. <https://docs.rs/tokio/latest/tokio/>
- `async-trait` / Rust reference — native `async fn` in traits is **not** dyn-compatible; "Native async fn dynamic dispatch in traits" is an accepted Rust project goal for 2026–2027. <https://docs.rs/async-trait/> · <https://doc.rust-lang.org/reference/items/traits.html#dyn-compatibility> · <https://goals.rust-lang.org/2026/afidt-box.html>
- YAML crates — `serde_yaml` 0.9.34+deprecated archived 2024-03-25; `serde_yml` deprecated with RUSTSEC-2025-0068 (unsound); maintained forks `yaml_serde` 0.10.7 (official YAML org), `serde_yaml_ng` 0.10.0, `serde_norway` 0.9.42; `yaml-rust` unmaintained (RUSTSEC-2024-0320). Scalar-resolution differences between YAML 1.1 and 1.2 parsers are a real config-compat hazard. <https://crates.io/crates/yaml_serde> · <https://rustsec.org/advisories/RUSTSEC-2025-0068.html>
- `humantime` / `humantime-serde` 1.1.1 — grammar differs from Go's `time.ParseDuration` (no signed durations; superset of units incl. `d`/`w`/`M`/`y`; fractional support only from 2.3.0). <https://docs.rs/humantime/latest/humantime/fn.parse_duration.html> · <https://github.com/golang/go/blob/master/src/time/format.go>
- `axum` / `axum-server` / `tower-sessions` — TLS via `axum_server::tls_rustls::RustlsConfig`; sessions via `SessionManagerLayer` + `MemoryStore`; `rustls` crypto providers `ring` vs `aws-lc-rs` (the latter needs a C/C++ toolchain and a large vendored tree). <https://docs.rs/axum-server/latest/axum_server/tls_rustls/> · <https://docs.rs/tower_sessions/latest/tower_sessions/> · <https://docs.rs/rustls/latest/rustls/>
- `askama` — compile-time Jinja-style templates, auto HTML-escaping, template/struct drift fails the build. <https://github.com/askama-rs/askama>
- CSRF crates are fragmented and version-pinned (`axum-csrf` → axum 0.7; `axum-csrf-sync-pattern` → axum 0.6, unmaintained); `tower-sec-fetch` covers the Fetch-Metadata half. Recommend a hand-written middleware. <https://crates.io/crates/axum-csrf-sync-pattern> · <https://crates.io/crates/tower-sec-fetch>
- `inventory` / `linkme` — life-before-main and distributed-slice plugin registration; deliberately **not** recommended here. <https://docs.rs/inventory/latest/inventory/>
- `command-group` is deprecated in favour of `process-wrap`; `tokio::process::Command::process_group()` covers the hook-tree case without an extra dependency. <https://github.com/watchexec/command-group>

---
*Architecture research for: dellfanctl — Rust port of a Go IPMI/SMART fan-control daemon*
*Researched: 2026-12-11*

