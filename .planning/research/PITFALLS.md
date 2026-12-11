# Pitfalls Research

**Domain:** Linux daemon controlling Dell PowerEdge fans via `ipmitool` raw OEM commands + `smartctl`, with an embedded operator web UI — being **ported from Go 1.24.4 to Rust**
**Researched:** 2026-12-11
**Confidence:** HIGH for language/runtime semantics and for claims about the existing Go code (both read directly); MEDIUM for ecosystem/practice claims

> **Scope note.** This is a *port*, not a greenfield build. `CONCERNS.md` already documents the Go daemon's known issues; nothing here repeats them. Everything below is a way the **port itself** can lose a property the Go daemon has, or introduce a new failure the Go daemon cannot have. The dominant risk class is not "Rust is worse" — it is that Go's semantics are *implicit* (defer ordering, blocking `cmd.Run()`, dropped ticks, `Default()`-then-overlay YAML decoding, NaN-tolerant comparisons) and a faithful-looking Rust rewrite silently changes them.
>
> **Phase labels used below** (the roadmap may rename them; the mapping is by responsibility):
> **P1** Foundations & Safety Skeleton (crate layout, static build, config/inventory IO, subprocess runner, ipmi/smart wrappers)
> **P2** Discovery, Inventory & Gate Parity (probe, classify, identity, drift diff, approve, migrate, CLI verbs)
> **P3** Control Loop & Safety Fallback (tick, EMA, groups, curve, ramp, fallback, hooks, shutdown/revert)
> **P4** Fail-Closed Web UI (bind policy, TLS, session auth, CSRF/Origin, API lockdown)
> **P5** Deployment & Release Parity (systemd, Docker, TrueNAS catalog, `install.sh`, release workflow)
> **P6** Cutover & Hardware Validation (golden-file compat, dry-run, one-tick, hardware sign-off, rollback)

---

## Critical Pitfalls

### Pitfall 1: An orphaned `ipmitool` child outlives its timeout and lands *after* the auto-mode fallback

**What goes wrong:**
The safety property "hand the fans back to the iDRAC" is a single `ipmitool raw 0x30 0x30 0x01 0x01` (auto) that must be the *last* thing the daemon sends. In Go, `execx.Run` uses `exec.CommandContext` + `cmd.Run()`, which kills the child on deadline **and waits for it to exit before returning** — so the next command is never issued while a previous `ipmitool` is still touching `/dev/ipmi0`. In Rust the natural shape is `tokio::time::timeout(d, cmd.output())`; on `Elapsed` the future is **dropped**, `kill_on_drop` fires a `SIGKILL` that is *not awaited*, and control returns immediately. A `SetFanPercent` (`… 0x02 <zone> <pct>`) that was already inside the BMC when the kill was sent can still complete, and it can complete **after** the fallback's auto-mode command. Result: the iDRAC's algorithm is disabled and the fans sit at a stale manual percentage with the daemon reporting `auto_fallback`. A second, milder variant: the still-dying child holds `/dev/ipmi0`, so the *fallback command itself* fails with "Could not open device at /dev/ipmi0" and never lands.

**Why it happens:**
Rust's cancellation model is drop-based, not return-based, and `kill_on_drop` defaults to **false** — tokio's own docs state a spawned process "will, by default, continue to execute even after the `Child` handle has been dropped", and that reaping after a drop is best-effort. `std::process::Child` is worse: dropping it does not even kill, and leaves a zombie. Go's synchronous `Run()` hides all of this.

**How to avoid:**
1. Funnel **every** ipmitool invocation through one serialization point (a single `tokio::sync::Mutex` or a dedicated command queue). Never allow two ipmitool processes at once — `/dev/ipmi0` is not re-entrant, and the Go code relies on exactly one `sensor list` per tick plus strictly sequential mode/speed commands.
2. On timeout, do **not** rely on drop. Explicitly `child.kill().await` then `child.wait().await` before returning the timeout error, so the process is gone before the caller issues the next command.
3. Make the revert path drain that queue: `revert_on_exit` / safety fallback must acquire the same serialization point and must be the last command enqueued, after every in-flight manual-mode command has been killed **and reaped**.
4. Set `kill_on_drop(true)` anyway as a backstop for unexpected drops, and prefer `tokio::process` over `std::process` (std leaks zombies on drop).
5. Add an explicit assertion/test that no manual-mode command is in flight when auto-mode is sent.

**Warning signs:**
- `ipmitool` processes visible in `ps` after a daemon timeout; zombie `<defunct>` children accumulating in a long-running daemon.
- Log lines where "failed to set fan speed" is immediately followed by "returning fan control to iDRAC" with no gap, or where the fallback command itself fails with a device-open error.
- Fan RPM not responding after a reported fallback (fans pinned at the last commanded percentage).

**Phase to address:** P1 (subprocess runner contract), enforced again in P3 (fallback ordering) and P6 (hardware sign-off).

---

### Pitfall 2: A panic, `panic = "abort"`, or NaN-float divergence skips revert-on-exit and leaves the fans in manual mode

**What goes wrong:**
Three verified Rust/Go divergences, all reachable from a config file or a hardware edge case, all ending with fans stuck in manual mode and no daemon:

1. **`f64::clamp` panics** if `min > max`, `min` is NaN, or `max` is NaN. The Go daemon's hand-written `clamp()` never panics — it returns `v` when both comparisons are false. `smoothing.min_fan_pct` / `max_fan_pct` come straight from YAML, and go-yaml v3 resolves `.nan` / `.inf` into `float64`; `Config.Validate()` does **not** reject them because every NaN comparison is false. So `min_fan_pct: .nan` is a *valid* Go config that degrades gracefully and an *invalid* Rust one that panics mid-tick.
2. **NaN → 0 on float-to-int cast.** Rust's `as` cast rounds toward zero, maps NaN to `0`, and saturates out-of-range values. Go's `int(math.Round(NaN))` is implementation-defined and on amd64 yields a large negative number, which `ipmi.SetFanPercent`'s `0..=100` range check rejects with a logged error. A Rust port that reaches `pct as i32` on a NaN path passes the range check and sends `0x00` — **fans at 0%** — where Go would have refused.
3. **`panic = "abort"` in the release profile** (a common size/footprint optimization for a "smaller static binary") means no unwinding, therefore no `Drop`, therefore no revert-on-exit. Even with `panic = "unwind"`, a panic inside a `tokio::spawn`ed control task kills only that task: the process keeps serving the UI while nothing drives the fans and nothing reverts them.

**Why it happens:**
The Go code is written in a style where `defer c.revertOnExit()` runs on every exit path including panics, and where float edge cases are absorbed by comparisons that return false. Rust makes both of those assumptions explicit and easy to break. The "smaller binary" motivation for the port actively pushes toward `panic = "abort"` and aggressive `opt-level`/`strip` settings.

**How to avoid:**
1. Never call `f64::clamp` on config-supplied bounds. Validate explicitly: reject NaN/inf and `min >= max` for every float config field (`ema_alpha`, `min_fan_pct`, `max_fan_pct`, `max_step_up_pct`, `max_step_down_pct`, `min_change_pct`, `global_crit_c`, `recover_hysteresis_c`, `warn_c`, `crit_c`, `min_rpm`, curve points) at load time — this is a *deliberate* behavior tightening that must be documented as such.
2. Convert fan percentage to an integer only through a checked helper (`f64 -> Option<u8>`) that rejects NaN, infinity, and out-of-range, and never through `as`.
3. Keep `panic = "unwind"` in every profile. Run the control loop where a panic is observable: either on the main task with a supervisor that reverts, or in a spawned task joined by a watchdog that (a) issues auto-mode and (b) exits the process non-zero so systemd restarts it.
4. Add `ExecStopPost=/usr/local/bin/dellfanctl revert --config /etc/dellfanctl/config.yaml` to the systemd unit, and an equivalent `stop` hook for Docker/TrueNAS if feasible. This is the only defence against `SIGKILL` (OOM, `TimeoutStopSec` overrun, `kill -9`), which no in-process mechanism can survive.
5. Replicate the Go behaviour that a *failed* `SetAutoMode` is not treated as success: the Go controller only sets `autoActive = true` on success, and `holdAuto` therefore retries every tick. The safety-fallback branch does **not** retry while the trip condition persists — decide deliberately whether to preserve that hole or close it with a bounded retry, and record the decision.

**Warning signs:**
- Any `unwrap()`/`expect()`/indexing in the tick path.
- A release profile with `panic = "abort"`, or a control loop running in a detached `tokio::spawn` with no join/watchdog.
- Config values that reach arithmetic without an `is_finite()` check.
- Post-mortem evidence: daemon gone, `ipmitool raw 0x30 0x30 0x01 0x00` state still active, fans not following the iDRAC curve.

**Phase to address:** P1 (float validation helpers, profile settings), P3 (panic containment + revert supervision), P5 (`ExecStopPost`).

---

### Pitfall 3: Rust cancellation is a *drop*, not an early return — state transitions get abandoned mid-way

**What goes wrong:**
Go's `defer` guarantees cleanup on every return path, and a cancelled `context` only makes the *subprocess* fail; the surrounding function still runs to completion and records its bookkeeping. In Rust, cancelling a future drops it: everything after the current `.await` never runs, and any state transition split across an await can be left half-applied. Concretely in this daemon:

- **Inventory approval** (`Approve`): probe → `inventory.Save` (temp file + chmod + rename) → release lock → `InvalidateGate()`. If the HTTP handler future is dropped between the rename and `InvalidateGate` (client disconnect, timeout layer, `tokio::select!` on shutdown), the approved inventory is on disk but the running gate still holds the old verdict until the next `verify_interval` (default **15 minutes**). During that window the daemon reports stale drift.
- **Temp-file leakage**: Go's `defer os.Remove(name)` cleans up a failed atomic write. A cancelled Rust future leaves `.inventory-*.yaml` / `.config-*.yaml` / `.status-*.json` in `/etc/dellfanctl` unless the temp file is a RAII guard (`tempfile::NamedTempFile`, which removes on drop).
- **Tick cancellation mid-command**: wrapping the tick in `tokio::select!` against a shutdown token can drop it between `enter_manual()` and the fallback bookkeeping, or between two zone commands in `SetFanPercent` — leaving `manualActive`/`commandedPct` disagreeing with the BMC.
- **Hook shutdown**: the Go code deliberately defers `hookWG.Wait()` *before* `revertOnExit()` (LIFO), so shutdown blocks on hooks first. Any Rust port that mirrors the declaration order reproduces that, and if it *fixes* the order it changes shutdown timing against a 15-second `TimeoutStopSec`.

**Why it happens:**
Async Rust's cancellation is invisible at the call site — there is no `?`-shaped signal that a function can be abandoned at every `.await`. Go's `context` cancellation is also invisible, but it does not abort the function body.

**How to avoid:**
1. Never make the tick cancellable. Signal shutdown with a token/flag, let the in-flight tick finish (bounded), then run revert. Do not put the tick inside a `select!` arm.
2. Make every mutating operation either atomic or idempotent-with-recovery: write-then-rename with an RAII temp guard; invalidate the gate *before* returning success, or derive gate freshness from the file's mtime so a missed invalidation self-heals.
3. For HTTP handlers that must complete (approve, rescan), `tokio::spawn` the work and await the `JoinHandle` with a client-independent timeout — and make the operation safe to retry, because a browser that gives up will retry.
4. Audit every `defer` in the Go source and give each one an explicit Rust counterpart (`Drop` guard, `scopeguard`, or a "finally" block in a non-cancellable function). A grep for `defer` in the Go tree is the checklist.
5. Choose and document the shutdown order explicitly: drain in-flight ipmitool → revert to auto (hard-bounded, fresh context) → stop the HTTP server → wait for hooks (hard-bounded) → exit.

**Warning signs:**
- `.await` points inside functions that also mutate `manualActive` / `commandedPct` / `fallbackActive` / gate state.
- Temp files accumulating in the config directory.
- An approval that "didn't take effect" until the next verify interval.
- Handler code that assumes it will always reach its final line.

**Phase to address:** P1 (RAII temp-file and cancellation conventions), P3 (tick non-cancellability, shutdown order), P4 (handler detach for approve/rescan).

---

### Pitfall 4: Blocking I/O or a lock held across `.await` stalls the control tick and delays the safety fallback

**What goes wrong:**
The Go controller is a blocking, ticker-driven loop; the web server and sinks run on other goroutines. A direct Rust translation risks three stalls, each of which delays the safety fallback (a tick that cannot run cannot trip `safetyTrip`):

1. **`std::process::Command` inside an async task** blocks a runtime worker for up to the 10-second per-command timeout. On a `current_thread` runtime — a tempting choice for a low-footprint appliance daemon — that stalls *everything*, including the web UI and the tick. With a multi-thread runtime it still steals a worker and can starve the tick under concurrent SMART polls.
2. **Holding a `std::sync::Mutex` across `.await`** is a compile error (guard is not `Send`), which pushes people toward `tokio::sync::Mutex`. That compiles, and then a 90-second gate probe held under the controller lock freezes `Reconfigure`, `InvalidateGate`, and `SetStatusPath` — the exact calls the UI needs to tell the operator what is happening. `App.Approve` documents the inverse lock order ("a tick holds the controller lock while it calls Evaluate, so taking them in the opposite order here would deadlock"); a Rust port that collapses `App.mu` / `App.gateMu` / `Controller.mu` into one lock, or takes them in the other order, deadlocks the daemon with the fans in manual mode.
3. **The gate probe runs inside the tick's critical section.** `evaluateGate` is called from `applyTick` while `c.mu` is held, and it performs a full IPMI SDR walk plus a per-disk `smartctl -a` sweep (default probe timeout 90s). That is inherited behaviour, but in Rust the natural "fix" (make the probe a spawned task and await it under a tokio Mutex) makes the stall explicit and easy to mis-scope.

**Why it happens:**
Go's blocking model makes "hold a mutex across a slow subprocess" cheap and correct. Rust's async model makes it either illegal, or legal-but-pathological. The lock topology in the Go source is three separate mutexes with a documented ordering, which is easy to flatten during a rewrite.

**How to avoid:**
1. Use `tokio::process` for all subprocesses; if any blocking call is unavoidable, wrap it in `spawn_blocking` with a bounded pool.
2. Use a **multi-thread** runtime (`#[tokio::main(flavor = "multi_thread")]`), and give the control loop its own dedicated task/thread so a busy HTTP server cannot starve it.
3. Split state into a short-held "apply" lock (mode transitions, commanded percentage, gate verdict) and a long-running "probe" that runs **outside** that lock, publishing its result. The tick must never wait on the probe beyond a short, explicit budget; if the probe is still running, hold auto and report `incomplete` (fail closed) rather than blocking.
4. Preserve the documented lock order (probe/gate lock → controller apply lock, never the reverse) and write a test that exercises approve-while-ticking.
5. Cap SMART fan-out with a semaphore (the Go code spawns one goroutine per disk with no bound, which CONCERNS already flags); bounding it changes tick duration, so re-check `poll_interval` assumptions.
6. Instrument tick duration and emit a warning when a tick exceeds `poll_interval` — the Go daemon has no such metric, and this is the single cheapest early-warning signal for every stall in this list.

**Warning signs:**
- `std::sync::MutexGuard` living across an `.await` (clippy `await_holding_lock`).
- A `current_thread` runtime in the daemon binary.
- The UI hanging for tens of seconds during a rescan or gate re-verification.
- Tick cadence drifting well beyond `poll_interval` on a machine with many disks.

**Phase to address:** P1 (runtime + subprocess + lock conventions), P3 (probe outside the apply lock, tick-duration instrumentation).

---

### Pitfall 5: `tokio::time::interval` bursts missed ticks — a slow tick becomes a command storm

**What goes wrong:**
Go's `time.Ticker` drops ticks when the receiver is slow (channel capacity 1), so an over-long tick simply means fewer ticks. `tokio::time::interval` defaults to `MissedTickBehavior::Burst`: after a tick that overran the period, it fires the missed ticks back-to-back until caught up. The control tick is *routinely* over budget — a full gate probe can take 90 seconds against a 5-second `poll_interval`, and a single `smartctl` on a spun-down disk can take seconds. A Burst interval therefore produces a rapid sequence of poll/decide/apply cycles, each of which may issue `SetFanPercent` per zone. That is an ipmitool command storm against a BMC that is already slow, plus EMA/ramp state advancing on stale readings, plus `MinChangePct` suppression being bypassed because `commandedPct` changes each tick.

**Why it happens:**
The two APIs look identical and are not. Tokio's docs state the `Burst` default explicitly and note it is kept "to preserve backwards compatibility" — with *tokio's* history, not the Go daemon's.

**How to avoid:**
1. Set `interval.set_missed_tick_behavior(MissedTickBehavior::Skip)` (closest to Go's drop semantics) or `Delay`. Pick one deliberately and document it; `Skip` preserves the "ticks are multiples of the period from start" property, `Delay` preserves "at least `period` between ticks".
2. Keep the Go daemon's "tick once immediately on start" behaviour — `interval.tick()` completes immediately on first call, matching `c.tick(ctx)` before the loop.
3. Bound the tick itself: give the whole tick a deadline (probe + poll + apply) and, on overrun, record it and continue rather than queueing work.
4. Add a test that forces a tick to overrun and asserts exactly one follow-up tick, not N.

**Warning signs:**
- Back-to-back `tick` log lines with no gap after a slow probe.
- ipmitool invocation rate spiking after a rescan or a gate re-verification.
- Fan speed oscillating in a way that contradicts `max_step_up_pct` / `ramp_down_hold_ticks`.

**Phase to address:** P3.

---

### Pitfall 6: Losing the "defaults, then overlay" config load silently disables the safety net

**What goes wrong:**
`model.Load` builds `cfg := model.Default()` and then decodes the YAML *on top of it*, so every key the operator omitted keeps a safe default: `poll_interval: 5s`, `dell.manual_mode_cmd` / `auto_mode_cmd` / `set_speed_prefix` / `zones: ["0xff"]`, `smoothing.ema_alpha: 0.35`, `min_fan_pct: 12`, `max_fan_pct: 100`, `ramp_down_hold_ticks: 6`, `safety.global_crit_c: 75`, `recover_hysteresis_c: 8`, `recover_good_ticks: 12`, `max_consecutive_errors: 5`, **`revert_on_exit: true`**, `inventory.verify_interval: 15m`, `probe_timeout: 90s`, `webui.listen_addr: 127.0.0.1:9837`. The natural Rust equivalent — `#[serde(default)]` on the struct, or `Default::default()` — yields **zeros**, not these values. A config that omits the whole `safety:` block (perfectly legal today) would then load with `global_crit_c = 0` (**no critical-temperature trip at all**), `revert_on_exit = false` (**no revert on shutdown**), `max_consecutive_errors = 0` (permanent immediate fallback), `recover_good_ticks = 0` (instant resume), and empty `dell.*` command lists (caught by `Validate`, so the daemon refuses to start — the only reason this is not catastrophic on day one).

**Why it happens:**
serde's `default` and Go's "decode onto a pre-populated struct" are different operations. The Go defaults live in a function (`model.Default()`), not in struct tags, so a reader porting field-by-field never sees them.

**How to avoid:**
1. Implement a single `Config::defaults()` that mirrors `model.Default()` field-for-field, and make every field's serde default call into it (`#[serde(default = "default_poll_interval")]` or a `#[serde(default)]` on a wrapper that uses `Config::defaults()`), so an omitted key can never produce a zero.
2. Add a golden test: for each of a corpus of real-world config shapes (minimal, full, v1-with-`sensors:`, exporter-blocks-present, every-field-omitted), assert that the **effective** Rust config equals the effective Go config. Ideally generate the expected values by running the Go binary once against each fixture and dumping the resolved config as JSON.
3. Treat `revert_on_exit`, `global_crit_c`, `max_consecutive_errors`, `recover_good_ticks`, and the `dell.*` command lists as safety-critical defaults: assert them individually in a unit test so a future refactor cannot silently zero them.
4. Preserve `Validate()`'s checks exactly, including the ones that look pedantic (curve sorted by `temp_c`, `max_fan_pct > min_fan_pct`, `ema_alpha` in (0,1], group selector presence) — a config that used to be rejected must still be rejected, and a config that used to be accepted must still be accepted.

**Warning signs:**
- `#[serde(default)]` appearing on a struct rather than on individual fields with explicit default functions.
- A config with no `safety:` block behaving differently after the port.
- The daemon starting successfully with a config that omits `dell:` (impossible in Go).
- Divergence between `config.example.yaml` and the code defaults.

**Phase to address:** P1 (loader + golden corpus), P6 (cutover verification).

---

### Pitfall 7: Inventory identity, ID slugging, classification, or float rounding drifts by one bit — the gate locks shut permanently

**What goes wrong:**
The gate compares a fresh probe against the approved inventory using `Sensor.Identity()` — for IPMI, `ipmi:<ipmi_name>:<occurrence>`; for SMART, `smart:<device>:<device_type>` — and then compares descriptive attributes with exact float equality (`before.WarnC != after.WarnC`, `CritC`, `MinRPM`) and exact class equality. Every one of those is a place where a "harmless" port difference turns into permanent fail-closed drift that no operator can clear without re-approving:

- **Occurrence index.** `Occurrence` is a 1-based index counted over *every* row of `ipmitool sensor list`, including rows with no numeric reading and rows whose unit is not degrees/RPM. The runtime poll recomputes it the same way. If the Rust parser skips, trims, or orders rows differently (e.g. requires ≥10 fields where Go requires ≥4, or filters `na` rows before counting), every IPMI identity shifts and the whole inventory reads as added+missing.
- **Row parsing.** Go splits on `|`, trims each field, requires ≥4 fields, takes `fields[0]` as name and `fields[3]` as status, and treats `ParseFloat` failure as "no reading". `sdr elist full` is merged by a two-pointer name walk that assumes entities are an ordered subsequence of the sensor list.
- **Classification.** `classify.IPMISensor` is an ordered rule list of case-insensitive regexes plus an entity-prefix fallback (`3.` + "degrees" → cpu). Order matters (`inlet` before `exhaust`; `fan.*rpm|^fan\s*\d` before `dimm|memory`). One reordered rule reclassifies sensors → `Reclassified` drift. The regexes are RE2-compatible, so Rust's `regex` crate can express them, but `(?i)` semantics and `\b` must be checked.
- **Display name and ID.** `DisplayName` renames a bare `Temp` on a CPU class to `CPU<n> Temp` using a *global* CPU counter; `uniqueID` slugs with `[^a-z0-9]+` → `-`, trims leading/trailing `-`, and appends `-2`, `-3` on collision. `slug()` uses Go's `strings.ToLower`; Rust's `to_lowercase` differs on some Unicode. A different slug changes IDs written by `discover`, which breaks hand-written `sensor_ids` and `sensor_overrides` references.
- **Float rounding.** There are *two different* rounding functions in the Go code: `discover.round1` is `float64(int(f*10+0.5))/10` (truncate-after-add) and `control.round1` is `math.Round(f*10)/10`. `MinRPM` is derived with the former. Unifying them, or using `f64::round()` where Go used the truncating form, can change `min_rpm` by 0.1 — and `attributeFields` compares `MinRPM` with `!=`, so that is `Changed` drift.
- **YAML float formatting.** If the Rust writer emits a value that does not round-trip bit-identically (or emits `45.0` where Go emitted `45`), the *parsed* value is usually still equal, but any textual or hash-based comparison downstream will differ. Verify round-trip, not just appearance.

**Why it happens:**
All of this is load-bearing safety machinery that looks like incidental parsing code. The port is explicitly "parity, not restructuring", but the identity/drift rules are exactly the kind of code that gets tidied.

**How to avoid:**
1. Capture **raw `ipmitool sensor list`, `ipmitool sdr elist full`, and `smartctl --scan -j` / `smartctl -a -j` / `smartctl -A -j` output from the real target hardware** before the port lands, and build parser golden tests against them. This is the single highest-leverage mitigation in the whole milestone (see Pitfall 8).
2. Port `classify`, `slug`, `uniqueID`, `DisplayName`, `MergeEntities`, and both `round1` functions as **verbatim transliterations** with table-driven tests, including negative cases (duplicate names, `na` readings, non-temp units, missing entity rows).
3. Add a differential test: run the Go `discover`/`inventory status` against the captured fixtures, then the Rust equivalent, and diff the resulting sensor lists and drift lines byte-for-byte.
4. Assert in a test that a probe of *unchanged* hardware against an *unchanged* inventory produces zero drift — including after a Rust-written inventory is read back.
5. Never use a `HashMap` where iteration order affects output (occurrence counting, drift ordering, group resolution, JSON key order in `status.json`). Use `Vec`, `BTreeMap`, or `IndexMap`.

**Warning signs:**
- `HashMap` in discovery, identity, or drift code.
- A parser that filters rows before counting occurrences.
- "We simplified the classification rules."
- Drift reports that mention every sensor as added *and* missing after a re-probe.
- `min_rpm`/`warn_c`/`crit_c` values differing in the last decimal from the Go output.

**Phase to address:** P2 (verbatim port + golden fixtures), P6 (differential verification against the Go binary).

---

### Pitfall 8: No hardware test harness means port mistakes are discovered on the only machine that can express them

**What goes wrong:**
The project explicitly declines an `ipmitool`/`smartctl` test harness, and validates hardware paths manually. That removes the automatic safety net for exactly the code that decides fan speed. The failure mode is not "a bug slips through" — it is that the bug is discovered *after* cutover, on a headless server, with fans either pinned or following the iDRAC unexpectedly, and with no rollback path except reinstalling the Go binary.

**Why it happens:**
The harness was declined, but the *fixtures* were not. Raw command output is cheap to capture and is not a harness; without it, every parser, classifier, and identity rule is ported by reading Go code and guessing at BMC output.

**How to avoid:**
1. **Before the port replaces the Go daemon**, capture from the real target(s): full `ipmitool sensor list`, `ipmitool sdr elist full`, `smartctl --scan -j`, and per-device `smartctl -a -j` and `-A -j`, plus the exact `ipmitool raw` invocations the daemon issues (manual mode, auto mode, one set-speed per zone) and their stdout/stderr/exit codes. Store them under a fixtures directory in the repo.
2. Build a **fake-binary harness** — not a hardware harness: a stub `ipmitool`/`smartctl` on `PATH` (the config already takes `ipmitool_path` / `smartctl_path`) that replays fixtures, can be told to hang (timeout path), exit non-zero, emit garbage, or emit a *different* sensor count (drift path). This exercises the control loop, gate, fallback, and shutdown end-to-end with no BMC, and is squarely within the "no harness" constraint because it never touches hardware.
3. Use the stub to assert the safety invariants as tests: no manual command when the gate is not OK; auto-mode issued on critical threshold, low fan RPM, stale required sensor, and repeated IPMI failure; auto-mode issued on clean shutdown; no command issued while another is in flight.
4. Keep the Go binary available during P6 and run both against the same fixtures for a differential comparison.
5. Sequence the cutover so the first real run is `run --dry-run`, then `run --once`, then the service — exactly the sequence `install.sh` already prints. Do not skip `--once`.

**Warning signs:**
- Parser code written without any captured real output.
- "We'll validate on hardware later" in a plan with no fixture artifact.
- A cutover plan with no stated rollback (reinstall Go binary + restore config/inventory backup).

**Phase to address:** P2 (fixture capture is a P2 entry criterion), P3 (stub-based safety tests), P6 (differential + staged cutover).

---

### Pitfall 9: Subprocess exit-status semantics change which sensors count as readable

**What goes wrong:**
`execx.Run` treats **any** non-zero exit as an error and returns an **empty stdout** — it never inspects stdout on failure. `smart.ReadInfo`'s doc comment claims the opposite ("smartctl's exit code is nonzero whenever ANY SMART status bit is set … a nonzero exit is tolerated as long as JSON was produced"), but the implementation cannot tolerate it, because `execx.Run` discards the output first; `read()`'s `if out == "" && err != nil` is effectively "always return the error". Rust's `Command::output()` returns `Ok(Output)` with a non-zero `status` and the full stdout, so a port has three mutually exclusive behaviours to choose from, and each changes the safety outcome:

- **Faithful (reject non-zero)**: keeps parity, keeps a latent bug — disks behind a controller that returns a benign non-zero exit are counted as *unreadable*, which makes the probe `Incomplete` (gate blocks) or, in the poll path, increments `staleTicks` on a required disk sensor and eventually trips the safety fallback.
- **Intended (tolerate non-zero when JSON parses)**: matches the comment, changes behaviour — more disks become readable, the gate may now pass where it used to block, and the fallback may stop tripping.
- **Naive (ignore exit status entirely)**: accepts garbage/partial output, and turns a hard `ipmitool` failure into a "successful" empty sensor list.

`ipmitool` has the same shape: a non-zero exit with usable stderr must still be an error, and a *successful* exit with unparseable output must still be an error (Go's parsers return an error on unparseable JSON).

**Why it happens:**
Rust surfaces exit status as data; Go's wrapper hides it behind an error. The doc comment and the implementation disagree, so "port the comment" and "port the code" produce different daemons.

**How to avoid:**
1. Decide explicitly, per binary, and record the decision: for `ipmitool`, non-zero exit is always an error (its raw commands must not be assumed applied); for `smartctl`, choose between parity and the documented intent, and if you choose the intent, treat "no JSON / unparseable JSON / no temperature" as an error regardless of exit status.
2. Whatever you choose, **never** let a non-zero exit with usable output silently become a *successful empty reading*. The failure must be visible as `stale`/`incomplete`, which is what keeps the gate and the fallback fail-closed.
3. Preserve the distinction between "timed out" and "failed" in the error type — Go returns a distinct `timed out after %s` message, and the operator-facing logs and the UI's drift lines surface it.
4. Add fixture cases for: exit 0 + valid output, exit 0 + garbage, exit non-zero + valid JSON, exit non-zero + empty, timeout, and command-not-found.

**Warning signs:**
- `let out = cmd.output().await?;` with no `status.success()` check anywhere.
- A `smartctl` wrapper that "helpfully" tolerates non-zero without a corresponding decision record.
- Disk sensors that suddenly stop tripping the fallback after the port (or suddenly start).

**Phase to address:** P1 (runner semantics), P2/P3 (fixture-driven behaviour tests).

---

### Pitfall 10: The fail-closed bind gate is implemented as a warning, and cookie flags break the default loopback login

**What goes wrong:**
Two requirements interact badly:

1. **"A non-loopback bind without TLS + username + password makes the daemon refuse to start."** The Go daemon logs a warning and starts anyway when the web UI fails (`App.Run` catches `NewServer`/`Start` errors and continues), because the UI is optional and fan control is not. A Rust port that reuses that shape — or that validates the bind policy in a request handler or a `tracing::warn!` — will happily serve an unauthenticated privileged UI on `0.0.0.0`. The check must be a **hard startup refusal** (non-zero exit, before any listener binds), and it must treat `0.0.0.0`, `::`, `[::]`, and a hostname that resolves off-loopback as non-loopback.
2. **Cookie flags.** The default bind is `127.0.0.1` with **no TLS**, so an unconditional `Secure` flag makes the browser refuse to store the session cookie over plain HTTP and login silently fails on the default configuration. `SameSite=Strict` is safe here (the UI is self-contained) but `__Host-` prefixes are unusable without TLS. Conversely, on the TLS path, a missing `Secure` or a session cookie without `HttpOnly` re-opens exactly the leak the project is removing.

**Why it happens:**
The requirement is "never silently expose an unauthenticated privileged UI", and the Go precedent is "log and continue". The cookie-flag defaults in most Rust cookie middleware assume HTTPS.

**How to avoid:**
1. Implement the bind gate as a pure function over the resolved config (`fn check_bind_policy(cfg) -> Result<(), StartupError>`) and call it before anything binds; exit non-zero with a message naming the missing pieces. Unit-test `127.0.0.1`, `localhost`, `[::1]`, `0.0.0.0`, `::`, `192.168.1.5`, and a hostname.
2. Derive cookie flags from whether TLS is actually enabled: `Secure` only over TLS; `HttpOnly` always; `SameSite=Strict` (or `Lax` if a reverse proxy needs top-level navigation); `Path=/`; no `Domain`.
3. Session lifecycle: server-side session store with a random 128-bit+ id, fixed idle and absolute expiry, **regenerate the session id on login** (session fixation), and invalidate server-side on logout — a stateless signed cookie cannot be revoked and is the wrong shape for a privileged UI.
4. Hash the password at rest (argon2/bcrypt) rather than comparing a plaintext config string; if the config must stay a plaintext field for compatibility, document it and ensure the config file keeps mode `0600` (see Pitfall 12) — and never log the password, the session id, or the `Authorization`/`Cookie` header.
5. Rate-limit failed logins; a single-user UI with no lockout is a free brute-force oracle on a headless box.
6. Remove the bearer-token and `?token=` paths outright, and make sure the removal is not partial (e.g. a leftover `?token=` acceptance in a middleware or a `WWW-Authenticate: Bearer` response).

**Warning signs:**
- A `warn!` where the requirement says "refuse to start".
- A test suite with no case for `0.0.0.0` without credentials.
- `Secure` hardcoded on the session cookie.
- Login working over TLS and failing on `http://127.0.0.1:9837` (or vice versa).

**Phase to address:** P4 (gate + auth), P5 (unit/deployment defaults).

---

### Pitfall 11: CSRF, Origin validation, reflected flash messages, and static-file serving regress while the UI is rewritten

**What goes wrong:**
The Go UI has no CSRF protection (documented), and its templates are rendered by `html/template`, which is **context-aware auto-escaping**. A Rust rewrite typically swaps in a different templating approach, and three things regress at once:

1. **Reflected XSS.** The UI reflects `?msg=` and `?err=` query parameters into the page (`handleInventory`, `handleGroups`, `handleReporting` read `r.URL.Query().Get("msg"/"err")`). Any template engine used without HTML auto-escaping by default — or any hand-rolled `format!`/`write!` rendering — turns those into an XSS vector on a privileged page. `minijinja` auto-escapes only for `.html`/`.htm`/`.xml` by default; `askama` escapes by default but only for HTML output types; raw `{{ }}`/`|safe` filters undo it.
2. **CSRF and Origin/Referer.** Forms POST to `/groups`, `/reporting`, `/inventory/approve`, `/inventory/rescan`; the API has `PUT /api/groups`, `PUT /api/reporting`, `POST /api/inventory/approve`, `POST /api/rescan`. Cookie-based session auth makes all of these CSRF-reachable. A correct implementation needs **both** a CSRF token (per-session, compared in constant time, not in the URL) **and** Origin/Referer validation — and it must **fail closed when both headers are absent**, because a cross-origin form POST with `Referrer-Policy: no-referrer` sends neither. The Origin comparison must include scheme **and port** (`https://192.168.1.5:9837`), must not be satisfied by a prefix match, and must not be defeated by a `Host` header the attacker controls when the daemon is behind a proxy.
3. **Static file serving.** The Go handler builds `"static/" + path` and reads from an `embed.FS`, which rejects `..` segments. A Rust handler using `axum::extract::Path`, `ServeDir`, or a hand-rolled `include_dir` lookup must reject traversal, percent-encoded traversal (`%2e%2e%2f`), and absolute paths — and must not accidentally expose the templates directory.
4. **"API reachable only through the UI" is an authorization boundary, not a route rename.** The requirement is that no client can drive the API without an authenticated UI session. That means the API routes must sit behind the same session middleware, must reject requests without a valid session cookie **and** a valid CSRF token for state changes, and must not accept a "same-origin" claim based on the `Host` header alone. It also means the UI's own JS is now the only client — so any "convenience" bearer/header auth added for testing breaks the requirement.

**Why it happens:**
The Go implementation's safety here is partly accidental (auto-escaping, `embed.FS` path validation) and partly absent (CSRF). Rewriting the presentation layer in Rust re-opens the accidental parts and gives an opportunity to finally fix the absent ones — but only if it is planned.

**How to avoid:**
1. Pick a template engine with HTML auto-escaping on by default, and add a test that renders `?err=<script>alert(1)</script>` and asserts the output is escaped. Audit every `|safe` / `{{ }}` / `Html<String>` usage.
2. Implement a single `require_session` + `require_csrf` middleware applied to **all** routes except the login page and static assets; add `Cache-Control: no-store` on authenticated pages; add `X-Frame-Options: DENY` / `frame-ancestors 'none'` and a restrictive `Content-Security-Policy` (the UI ships one CSS file and no third-party assets, so a strict CSP is cheap).
3. Origin/Referer validation: compare against a configured/derived expected origin including scheme and port; reject when both headers are missing on a state-changing request; do not treat `Referer` as optional once `Origin` is absent.
4. Keep the CSRF token out of the URL and out of `localStorage`; render it into the page (or a non-`HttpOnly` cookie paired with the `HttpOnly` session cookie) and rotate it on login.
5. Static handler: resolve against an allowlist of embedded asset names, or canonicalize and assert the result stays inside the asset root; serve with an explicit content type and `X-Content-Type-Options: nosniff`.
6. Add tests for every mutating route with: no session, valid session but no CSRF token, valid session + CSRF token + foreign `Origin`, valid session + CSRF + correct `Origin`.

**Warning signs:**
- A template engine chosen without checking its default escaping.
- A CSRF implementation that only checks `Origin` when present.
- `/api/*` routes registered outside the session middleware.
- A static handler that concatenates a request path.

**Phase to address:** P4.

---

### Pitfall 12: The static musl build, the container base image, and the shutdown budget all drift in the same direction

**What goes wrong:**
Three build/deploy decisions that look like pure optimization each break a safety property:

1. **TLS in a static musl binary.** The daemon needs a TLS *server*. `rustls` with the `ring` provider requires a C toolchain for the target (`cc`, `ar`); `aws-lc-rs` needs CMake plus a C compiler and is markedly harder to cross-compile to musl. A CI job that cross-compiles with `cargo build --target x86_64-unknown-linux-musl` and no `musl-gcc`/`cargo-zigbuild`/`cross` fails at the `ring` build script, and the tempting workaround ("drop TLS", "use openssl", "vendor a C lib") is a security regression. `rustls` + `ring` + `rcgen` (self-signed generation) is the low-friction combination; verify it builds **in CI on the release runner**, not just locally.
2. **musl thread stacks.** musl's default thread stack is 128 KB (80 KB before 1.1.21) versus glibc's much larger default. Rust's `std::thread` uses 2 MiB on Tier-1 platforms, so tokio workers are fine — but any thread created outside `std` (a C dependency, a direct `pthread_create`, or a deliberately lowered `RUST_MIN_STACK`) inherits musl's small default. A deep YAML/JSON parse or a large `format!` buffer in the tick can stack-overflow on the target while the glibc dev build is fine. Do not shrink thread stacks to "save footprint" on an appliance daemon.
3. **The container base image.** The current image is `debian:bookworm-slim` with `ipmitool`, `smartmontools`, `ca-certificates`, and `procps`. The port's motivation ("smaller static binary, lower footprint") invites `scratch`/`distroless`. That breaks `ipmitool` and `smartctl` (the daemon cannot function), breaks the TrueNAS healthcheck (`pgrep dellfanctl`, which needs `procps`), and breaks `/bin/sh -c` hooks. Keep a glibc base with those four packages.
4. **Shutdown budget.** The systemd unit sets `TimeoutStopSec=15` and the compose/catalog set `stop_grace_period: 15s`, sized for the Go daemon's shutdown. A Rust shutdown that drains in-flight ipmitool, reverts (up to 10s), stops the HTTP server (5s), and then waits for hooks (up to 10s each) can exceed 15s, at which point systemd/Docker sends `SIGKILL` and **the revert never happens**. Either bound the Rust shutdown well under 15s (revert first, hooks after, hard deadlines) or raise the budget in the unit, the compose file, and the catalog template together.

**Why it happens:**
"Smaller and more static" is the stated motivation for the port, and every one of these optimizations is individually reasonable. The Go daemon's static `CGO_ENABLED=0` binary set the expectation that static == free.

**How to avoid:**
1. Build the release artifact in CI with the exact toolchain the release workflow uses, and assert the binary is statically linked (`file`/`ldd` check) and that `dellfanctl version` reports the injected tag.
2. Pin the TLS provider decision (`rustls` + `ring`, `rcgen` for self-signed) in the stack decision and verify a musl build of it in CI before P4 is considered done.
3. Set explicit stack sizes for any thread you spawn yourself; never lower `RUST_MIN_STACK`; avoid recursion-heavy parsers on small-stack threads.
4. Keep `debian:bookworm-slim` (or equivalent) with `ipmitool`, `smartmontools`, `ca-certificates`, `procps`; add a container smoke test that runs `dellfanctl version`, `ipmitool -V`, `smartctl --version`, and `pgrep`.
5. Make shutdown ordering and deadlines explicit and assert the total worst case is under the configured grace period; update `TimeoutStopSec` / `stop_grace_period` / catalog `set_grace_period(15)` **in the same change** if not.
6. Add `ExecStopPost=… revert …` (Pitfall 2) so a `SIGKILL` still has a chance to hand control back.

**Warning signs:**
- A `Dockerfile` with `FROM scratch` or `distroless`.
- A release workflow that builds on `ubuntu-latest` without installing a musl C toolchain.
- Shutdown code with more than one 10-second bound in sequence.
- Unit/compose/catalog grace periods that were not revisited after the shutdown path changed.

**Phase to address:** P1 (build + toolchain), P4 (TLS dependency), P5 (image, unit, catalog, grace periods).

---

### Pitfall 13: Deployment contracts drift — asset names, checksums, CLI verbs, exit codes, and catalog versions

**What goes wrong:**
The deployment surface has hard external contracts that no compiler checks:

- `install.sh` greps the GitHub release JSON for assets named exactly `dellfanctl-linux-amd64` and `dellfanctl-linux-amd64.sha256`, verifies with `sha256sum -c` (so the checksum file must be in `sha256sum` format with a matching filename), installs to `/usr/local/bin/dellfanctl`, then calls `dellfanctl version`, `discover --config … [--force]`, `install-service --config … --unit-path … [--force]`, `inventory status/approve --config … --yes`, and `run --config … --dry-run|--once`. It relies on `set -euo pipefail`, so a changed exit code or a missing subcommand breaks the install.
- The CLI's exit codes are a contract: `2` for "no command / unknown command", `1` for a command error, and `exitDrift` (`2`) from `inventory status` / `inventory approve` / `status` when drift is pending. Monitoring scripts and the installer depend on these.
- `install-service` writes a unit from an embedded template with `LogsDirectory=`, `StandardOutput=append:%L/...`, and pre-creates `/var/log/dellfanctl` at `0750` because `LogsDirectory=` was observed to be unreliable. `install.sh` refuses to overwrite an existing unit or config without `--force-unit` / `--force-discover` — an upgrade must not silently clobber operator edits.
- The TrueNAS catalog is versioned: `trains/community/dellfanctl/<version>/` plus `app_versions.json` and `item.yaml`. The current tree already has an inconsistency to fix rather than copy — directory `1.0.0` with `version: 1.0.0`, but `app_version: v0.1.1` in `app.yaml` and image tag `v0.1.1` in `ix_values.yaml`. A new release needs a new version directory and a matching `app_versions.json` entry, and the image tag must match what the release workflow actually pushes.
- The catalog template exposes **no ports** today (the Go UI is loopback-only and the app is documented as exposing nothing), and the healthcheck is `pgrep dellfanctl`. The new requirement — operators reach the UI without an SSH tunnel — means adding a port question, a portal/ingress entry, and TLS/credential questions. That is a change to `questions.yaml`, `ix_values.yaml`, `app.yaml`, the `docker-compose.yaml` template, **and** the docs, and it must not be shipped half-applied (a port with no auth is exactly the exposure the milestone is closing).
- Container/device requirements: `privileged: true`, uid/gid 0, full read-write `/dev`, read-only `/run/udev`, and a list of capabilities in `app.yaml` that must stay in sync with the template's `add_caps`.

**Why it happens:**
These are cross-file, cross-repo contracts maintained by hand, and CONCERNS already flags the duplication. A port that "just rebuilds the binary" leaves every one of them stale.

**How to avoid:**
1. Treat `install.sh`, the systemd template, the `Dockerfile`, the compose file, the catalog directory, and the release workflow as **one deliverable** with a single checklist item per release, and add a CI job that asserts the invariants: asset names match, the checksum file parses with `sha256sum -c`, the pushed image tag matches `ix_values.yaml`, `app.yaml`'s `app_version` matches the image tag, and the catalog `version` directory matches `app_versions.json`.
2. Port the CLI verbs, flag names, and exit codes exactly (`discover`, `inventory status|approve`, `migrate`, `run`, `status`, `revert`, `set-speed`, `install-service`, `version`; `--config`, `--dry-run`, `--once`, `--no-auto-migrate`, `--force`, `--yes`, `--unit-path`, `--bin`, `--log-file`, `--ipmitool`), including `version` as a *subcommand* (not just `--version`) and `set-speed`'s lenient `Sscanf`-style integer parsing and `--yes` requirement.
3. Keep `install-service`'s belt-and-suspenders log-directory creation and its refuse-to-overwrite semantics.
4. Version the catalog correctly: new directory, updated `app_versions.json`, image tag aligned with the release, and the port/TLS/credential questions added atomically with the template.
5. Keep the `pgrep`-based healthcheck working (needs `procps`, and the process name must remain `dellfanctl`).
6. Document the upgrade path from a Go install to a Rust install explicitly: same binary path, same config/inventory paths, same unit name — so rollback is "reinstall the previous release".

**Warning signs:**
- `install.sh` and the release workflow disagreeing on the asset name.
- A CLI that returns `0` where Go returned `2`.
- A catalog directory whose `version`, `app_version`, and image tag disagree.
- A UI port added to the compose template but not to `questions.yaml` (or vice versa).

**Phase to address:** P5, with a compatibility audit in P6.

---

## Technical Debt Patterns

| Shortcut | Immediate Benefit | Long-term Cost | When Acceptable |
|---|---|---|---|
| Single `Arc<Mutex<Controller>>` instead of the Go daemon's three locks with a documented order | Much simpler code; no lock-order reasoning | Deadlock risk between tick, probe, and UI; a hung tick delays the safety fallback | Never — the lock split is a safety property |
| `#[serde(default)]` on the config struct instead of mirroring `model.Default()` | Less boilerplate | Silently zeroes `revert_on_exit`, `global_crit_c`, `max_consecutive_errors`, and the `dell.*` raw commands | Never |
| Typed-struct round trip for policy save (drop unknown keys) | Simple load/save | The web UI's "save policy" erases `mqtt`/`zabbix`/`prometheus`/`statsd` blocks the operator still has | Never — preserve unknown keys verbatim |
| `HashMap` where Go used an ordered slice/map | Idiomatic Rust | Nondeterministic sensor IDs, occurrence indices, drift ordering, and `status.json` key order | Never in discovery/drift/identity; fine for pure lookups |
| `panic = "abort"` + `strip` + `opt-level = "z"` for a smaller binary | Smaller artifact, matching the port's stated motivation | No unwinding → no `Drop` → no revert-on-exit; panics in spawned tasks are silent | Never for the control loop |
| Rewriting `classify`/`slug`/`round1` "cleanly" instead of transliterating | Nicer code | Class/ID/float drift → permanent gate lockout | Never in this milestone |
| Hand-rolled Go-duration parser | No dependency | Rejects `1h0m0s`, `1.5h`, `300ms` forms that existing configs use | Only with a golden corpus proving parity |
| Dropping `sensors:` legacy detection and auto-migration | Less code | Upgraded installs lose their approved inventory and fail closed with no explanation | Never — keep the detection and the warning |
| Deferring the `status.json` / `/api/state` field contract | Freedom to model state in Rust | Breaks operator scripts and dashboards that read the snapshot | Only with a documented, versioned migration |

## Integration Gotchas

| Integration | Common Mistake | Correct Approach |
|---|---|---|
| `ipmitool` / `/dev/ipmi0` | Running sensor reads and mode/speed commands concurrently (e.g. `join_all` over zones, or a UI rescan racing the tick) | Serialize every ipmitool invocation through one lock/queue; one `sensor list` per tick, strictly sequential mode/speed commands |
| `ipmitool` raw commands | Formatting the percent byte without zero padding (`{:x}` → `0xa`) or passing config hex through a shell | Emit exactly two hex digits (`0x{:02x}`), pass every byte as its own argv entry, never through `sh -c` |
| `smartctl` behind PERC/MegaRAID | Using the block device without `-d megaraid,N`, or treating a benign non-zero exit as success without checking the JSON | Keep `-d <type>` from `--scan -j`; decide and document the exit-status policy; require parseable JSON with a temperature |
| `smartctl` fan-out | One task per disk with no bound (inherited from Go) | Bound with a semaphore; re-check tick duration against `poll_interval` |
| Notification hooks (`/bin/sh -c`) | Killing only the `sh` child, leaving grandchildren holding the stdout pipe so `output()` hangs past the timeout | Spawn hooks in their own process group (`process_group(0)`) and kill the group, or read pipes with a deadline; bound total shutdown |
| Self-signed TLS | Generating a cert with only a DNS SAN, or regenerating on every start | Include **IP** SANs for the bind address (and `localhost`/`127.0.0.1`), persist cert+key next to the config at `0600`, log the fingerprint once |
| Reverse proxy in front of the UI | Validating `Origin` against the request `Host`, which the proxy rewrites | Compare against an explicitly configured expected origin; document the proxy requirement |
| systemd | Assuming `LogsDirectory=` creates the directory; ignoring `TimeoutStopSec` | Keep the explicit `mkdir` in `install-service`; bound shutdown under the grace period; add `ExecStopPost=… revert …` |
| Docker / TrueNAS | Switching to `scratch`/`distroless`, or shortening `stop_grace_period` | Keep a glibc base with `ipmitool`, `smartmontools`, `ca-certificates`, `procps`; keep `pgrep` healthcheck; keep 15s grace (or raise it deliberately) |
| `status.json` consumers | Changing field names, omission rules, or timestamp format | Reproduce the Go JSON contract exactly, including fields Go always emits (e.g. `approved_at` is emitted even when zero because `omitempty` does not apply to structs) |
| GitHub Releases / `install.sh` | Renaming the asset, emitting a non-`sha256sum` checksum file, or changing the injected version string | Keep `dellfanctl-linux-amd64(.sha256)`, `sha256sum -c`-compatible output, and `-X`/`env!`-style version injection verified by `dellfanctl version` |

## Performance Traps

| Trap | Symptoms | Prevention | When It Breaks |
|---|---|---|---|
| Tick duration exceeds `poll_interval` (probe inside the tick, slow disks) | Tick logs bunching; fallback decisions delayed by tens of seconds | Move the probe outside the apply lock; bound SMART concurrency; instrument tick duration | Immediately on a many-disk box; worse with `Burst` interval behaviour |
| Gate re-verification blocking the UI | Browser hangs during rescan/approve | Run the probe off the apply lock; return `incomplete` rather than blocking | Every 15 minutes by default |
| Unbounded `smartctl` concurrency | Storage controller contention; probe timeouts; false `Incomplete` | Semaphore with a small bound | 8+ disks behind one controller |
| `status.json` written every tick | Disk churn; latency on a slow/loaded filesystem | Keep the existing throttle (mode-change or 10s) and atomic rename; add `fsync` deliberately | Always, on a busy pool |
| Regex compilation per tick/resolution | Minor CPU, but `Group.Match` and `SensorOverride` patterns recompile on every `ResolveGroups` | Compile once and cache; keep Go's semantics | Negligible at this scale — do not over-engineer |
| Full probe on every gate evaluation | `verify_interval` (15m) is the only bound; a UI rescan forces one | Keep the freshness bound; cache probe results with an explicit TTL | Only matters if the UI is polled aggressively |

## Security Mistakes

| Mistake | Risk | Prevention |
|---|---|---|
| Bind gate implemented as a warning | Unauthenticated privileged UI on a routable interface | Hard startup refusal; test loopback and non-loopback binds |
| `Secure` cookie over plain-HTTP loopback | Login silently broken on the default configuration | Derive cookie flags from whether TLS is enabled |
| Session cookie without `HttpOnly`/`SameSite`, or a stateless signed cookie | Token theft via XSS; unrevocable sessions | Server-side session store, `HttpOnly`, `SameSite=Strict`, rotate on login, invalidate on logout |
| CSRF check that tolerates a missing `Origin` **and** `Referer` | Cross-origin form POST approves inventory or rewrites curves | Fail closed when both are absent; compare scheme+host+port exactly; add a per-session CSRF token |
| Reflected `?msg=`/`?err=` rendered without escaping | XSS on a privileged page | Auto-escaping template engine; explicit escaping test |
| `/api/*` registered outside the session middleware | The "UI-only API" requirement is defeated by a curl one-liner | One middleware stack for all routes; tests for unauthenticated API access |
| Path traversal in the static handler | Serving templates or arbitrary embedded files | Allowlist asset names or canonicalize-and-contain; reject percent-encoded traversal |
| Plaintext password in `config.yaml`, or config written `0644` | Credential disclosure; a writable policy file is also hook RCE | Keep `0600` on config/inventory (atomic temp file chmod'd **before** rename); hash the password; never log secrets |
| `status.json` at `0644` exposing sensor names, models, serials | Hardware inventory disclosure on a shared host | Preserve the current mode for compatibility, but document it; consider `0640` with a group |
| Hook commands executed as root via `/bin/sh -c` | A writable or attacker-influenced policy file is arbitrary root RCE | Keep the existing trust boundary documented; validate config ownership/permissions before loading; consider an argv-based hook form later |
| Self-signed cert regenerated each start | Session churn, browser re-warnings, operators disabling TLS | Persist cert+key, log the fingerprint, include IP SANs |
| No login rate limiting | Brute-force against a single-user UI | Throttle and back off on failed logins; log attempts without the password |

## UX Pitfalls

| Pitfall | User Impact | Better Approach |
|---|---|---|
| Removing bearer/`?token=` auth with no migration note | Existing operators' bookmarks, scripts, and reverse-proxy configs break silently on upgrade | Ship an explicit release note; since no compatibility path is wanted, make the failure loud and the fix obvious (a startup log line naming the new auth mode) |
| Self-signed TLS with no guidance | Browser warnings; operators click through or disable TLS | Print the cert fingerprint and a one-line "how to trust this" instruction at startup; document the operator-supplied-cert path |
| Requiring TLS+credentials for any non-loopback bind with no helper | Operators who just want LAN access get a refusal and no path forward | Make the refusal message list exactly what to set; provide a documented auto-generated-cert option |
| Approval flow that can be cancelled mid-way | "I approved it but nothing changed" | Detach approve/rescan from the request future; show probe progress; make the result visible in the UI after the fact |
| Losing the pending/approval explanation in the UI | Operators cannot tell "drift" from "probe incomplete" | Keep the existing mode labels and drift lines verbatim (`incomplete` vs `pending` vs `fallback`) |
| Errors that name Rust types instead of the operator's problem | Slower diagnosis on a headless box | Keep Go's operator-facing message shapes (e.g. `ipmitool … timed out after 10s`, `no approved inventory at …; run 'dellfanctl inventory approve'`) |

## "Looks Done But Isn't" Checklist

- [ ] **Subprocess runner:** Often missing kill-then-reap on timeout — verify no ipmitool child survives a timeout and no zombies accumulate over a long run.
- [ ] **Ticker:** Often missing `set_missed_tick_behavior` — verify a deliberately overlong tick produces exactly one follow-up tick.
- [ ] **Config loader:** Often missing the `Default()`-then-overlay semantics — verify a config with **no** `safety:` block still trips on critical temperature and still reverts on exit.
- [ ] **Policy save:** Often missing unknown-key preservation — verify saving policy from the UI leaves `mqtt`/`zabbix`/`prometheus`/`statsd` blocks byte-identical.
- [ ] **Inventory round trip:** Often missing float/ID parity — verify a Rust-written inventory re-read produces **zero** drift against unchanged hardware.
- [ ] **Discovery parser:** Often missing occurrence counting over unfiltered rows — verify duplicate-named sensors resolve to the same `Occurrence` as Go.
- [ ] **Gate:** Often missing the "probe failed" path — verify an `ipmitool` failure yields `Incomplete` (blocked), not `Pending` and not `OK`.
- [ ] **Safety fallback:** Often missing the retry-after-failed-auto-mode behaviour — verify a failed `SetAutoMode` is not recorded as success, and that the fallback command is retried or the gap is documented.
- [ ] **Shutdown:** Often missing the ordering — verify revert happens before waiting on hooks and completes inside `TimeoutStopSec`; verify `ExecStopPost` revert exists.
- [ ] **Panic containment:** Often missing a watchdog — verify a forced panic in the tick leaves the fans in auto mode and the process exits non-zero.
- [ ] **Bind gate:** Often missing hostname/`::` cases — verify `0.0.0.0`, `::`, and an off-loopback hostname all refuse to start without TLS+credentials.
- [ ] **Session auth:** Often missing id rotation and revocation — verify login rotates the session id and logout invalidates it server-side.
- [ ] **CSRF:** Often missing the both-headers-absent case — verify a POST with neither `Origin` nor `Referer` is rejected.
- [ ] **Templates:** Often missing escaping — verify a script payload in `?err=` renders escaped.
- [ ] **Static handler:** Often missing traversal rejection — verify `../`, `%2e%2e%2f`, and absolute paths return 404.
- [ ] **Static build:** Often missing the TLS-provider toolchain — verify CI builds the musl artifact with the TLS feature enabled and that the binary is statically linked.
- [ ] **Container image:** Often missing the runtime packages — verify `ipmitool`, `smartctl`, `pgrep`, and `/bin/sh` exist in the image.
- [ ] **Catalog:** Often missing the version bump — verify `app_versions.json`, `item.yaml`, the version directory, `app.yaml`'s `app_version`, and `ix_values.yaml`'s image tag all agree.
- [ ] **Installer:** Often missing the checksum contract — verify `sha256sum -c` succeeds on the published asset and that every subcommand `install.sh` calls exists with the same flags and exit codes.

## Recovery Strategies

| Pitfall | Recovery Cost | Recovery Steps |
|---|---|---|
| Fans stuck in manual mode after a crash/SIGKILL | LOW (if prepared) | `dellfanctl revert --config /etc/dellfanctl/config.yaml` (uses config `dell.*` or built-in defaults); `ExecStopPost` makes this automatic. Without it: iDRAC UI / `ipmitool raw 0x30 0x30 0x01 0x01` by hand |
| Permanent false drift after cutover | MEDIUM | Inspect `dellfanctl inventory status` drift lines; if identities/classes are wrong, the port's parser is at fault — roll back to the Go binary, restore the pre-cutover `inventory.yaml` backup, fix the parser, re-verify. **Do not** "fix" it by re-approving: that bakes the bug into the approved record |
| Config loads with zeroed safety defaults | HIGH | Daemon refuses to start or runs without a critical-temperature trip. Restore the pre-cutover `config.yaml`; add explicit values for every safety field; re-run the golden-config test |
| UI exposed unauthenticated off-loopback | HIGH | Stop the service; set `webui.listen_addr` to loopback or configure TLS+credentials; rotate the password; audit access logs |
| Orphaned ipmitool storm against the BMC | MEDIUM | Stop the daemon, `revert`, wait for the BMC to settle, restart with `Skip`/`Delay` tick behaviour and a bounded tick |
| Approval half-applied (inventory written, gate stale) | LOW | Force a re-evaluation (`inventory status` / UI rescan) or restart; make gate freshness derive from inventory mtime so it self-heals |
| Catalog/version mismatch in TrueNAS | LOW | Republish the catalog version directory with consistent `app.yaml`/`ix_values.yaml`/`app_versions.json`; users re-pull the catalog |
| Installer breaks on the new release | LOW | Publish corrected assets under the same names; `install.sh` verifies the checksum, so a bad asset is refused rather than installed |

## Pitfall-to-Phase Mapping

| Pitfall | Prevention Phase | Verification |
|---|---|---|
| 1. Orphaned ipmitool races the fallback | P1 (runner) + P3 (ordering) | Stub-binary test: force a timeout on a set-speed command, then assert auto-mode is issued only after the child is reaped and lands last |
| 2. Panic/abort/NaN skips revert | P1 (validation, profile) + P3 (watchdog) + P5 (`ExecStopPost`) | Unit tests for NaN bounds and NaN percentage; forced-panic test asserting auto mode and non-zero exit |
| 3. Cancellation abandons transitions | P1 (RAII conventions) + P3 (non-cancellable tick) + P4 (detached approve) | Cancel an approve mid-flight; assert no temp files and a self-healing gate; assert the tick cannot be dropped |
| 4. Blocking I/O / lock across await | P1 (runtime, subprocess, locks) + P3 (probe off the apply lock) | `clippy::await_holding_lock` clean; tick-duration metric under a slow-disk fixture; approve-while-ticking test |
| 5. Ticker burst storm | P3 | Overrun test asserting one follow-up tick; ipmitool invocation-count assertion |
| 6. Defaults-on-overlay lost | P1 + P6 | Golden-config corpus diffed against the Go binary's resolved config |
| 7. Identity/drift parity | P2 + P6 | Fixture-driven differential test of sensor lists, IDs, classes, and drift lines; zero-drift assertion on unchanged hardware |
| 8. No harness blind spot | P2 (fixtures) + P3 (stub harness) + P6 | Fixtures committed before the port lands; safety-invariant tests green with the stub; staged cutover documented |
| 9. Exit-status semantics | P1 + P2/P3 | Fixture matrix covering exit 0/non-zero/garbage/timeout for both binaries |
| 10. Bind gate + cookie flags | P4 + P5 | Bind-policy unit tests; login works on plain-HTTP loopback and on TLS; brute-force throttle test |
| 11. CSRF/Origin/XSS/traversal/API boundary | P4 | Per-route auth/CSRF matrix; escaping test; traversal test; unauthenticated API test |
| 12. musl build / image base / shutdown budget | P1 + P4 + P5 | CI builds musl+TLS; static-link assertion; container smoke test; shutdown worst-case under the grace period |
| 13. Deployment contract drift | P5 + P6 | CI invariants for asset names/checksums/tags; CLI exit-code tests; catalog consistency check; documented Go→Rust upgrade and rollback |

## Sources

**Primary sources read directly (HIGH confidence):**
- This repository's Go source: `internal/execx/execx.go`, `internal/ipmi/ipmi.go`, `internal/smart/smart.go`, `internal/control/control.go`, `internal/app/app.go`, `internal/model/{config,io,policy}.go`, `internal/inventory/inventory.go`, `internal/discover/{discover,probe}.go`, `internal/classify/classify.go`, `internal/curve/curve.go`, `internal/state/state.go`, `internal/webui/{server,forms}.go`, `cmd/dellfanctl/{main,install_service}.go`, `install.sh`, `Dockerfile`, `.github/workflows/release.yml`, `deploy/**`
- `.planning/PROJECT.md`, `.planning/codebase/{CONCERNS,ARCHITECTURE,STACK,INTEGRATIONS}.md`
- Tokio 1.54 docs — `MissedTickBehavior` (default `Burst`, kept for backwards compatibility), `tokio::process::Command` (`kill_on_drop` default false, drop-does-not-wait, zombie caveats, `process_group(0)`)
- Rust std 1.100 docs — `f64::clamp` ("Panics if `min > max`, `min` is NaN, or `max` is NaN")
- The Rust Reference — numeric cast semantics ("`NaN` will return `0`"; saturation for out-of-range)
- `go-yaml/yaml` v3 `resolve.go` — bool resolution table (`true`/`True`/`TRUE` only at resolve level), `.nan`/`.inf` float resolution, `0777`/`0o`/`0b`/`0x` integer forms, underscore stripping, timestamp formats, `!!merge` support; plus the v3 README statement that YAML 1.1 bools (`yes`/`no`/`on`/`off`) are still decoded **into typed bool fields**

**Secondary sources (MEDIUM confidence, cross-checked via search):**
- musl default thread stack size 128 KB (80 KB pre-1.1.21) and Rust `std::thread`'s 2 MiB Tier-1 default (musl wiki "Functional differences from glibc"; Rust std docs)
- `serde_yaml` unmaintained with RUSTSEC-2024-0449 (unsafe-libyaml); `serde_yml` now also marked unmaintained; `saphyr` / `yaml-rust2` as maintained pure-Rust options (crates.io, docs.rs, Rust forum threads)
- Axum/hyper drops the handler future on client disconnect or timeout-layer fire; detached `tokio::spawn` is the workaround (axum discussion #2811, StackOverflow, related PRs)
- Self-signed certificates require an **IP** SAN (not a DNS SAN) for address-based access (multiple OpenSSL/StackOverflow/serverfault sources)
- `Secure` cookies are refused over plain HTTP; `SameSite=None` requires `Secure` (MDN/web.dev/community sources)
- TrueNAS catalog layout: versioned `trains/{train}/{app}/<version>/` plus `app_versions.json` and `item.yaml` (truenas/apps CONTRIBUTIONS.md, catalog_update repo)
- `cargo-zigbuild` / `cross` / `musl-gcc` requirements for C-dependent crates such as `ring` in musl cross builds (community guides and issue threads)

**Known gaps / to verify during the port:**
- Exact behaviour of the chosen YAML crate for `yes`/`no`/`on`/`off` into `bool`, for `0777`-style octals, and for unquoted timestamps — must be pinned by the golden corpus, not assumed
- Whether the target hardware's `smartctl` ever returns a non-zero exit with usable JSON (decides Pitfall 9's parity-vs-intent choice)
- Whether any operator config in the wild relies on `yes`/`on` booleans, merge keys, or hex integers (decides how much dialect compatibility is required)
- The concrete TLS stack (`rustls` + `ring` + `rcgen` vs alternatives) is a STACK decision, not settled here

---
*Pitfalls research for: Rust port of the dellfanctl IPMI/SMART fan-control daemon*
*Researched: 2026-12-11*
