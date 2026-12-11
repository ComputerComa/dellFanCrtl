# Stack Research

**Domain:** Linux daemon — Dell PowerEdge fan control via `ipmitool`/`smartctl`, with an embedded operator web UI. Rust port of an existing Go 1.24.4 daemon.
**Researched:** 2026-12-11
**Confidence:** HIGH overall. Every version below was verified against the crates.io API, docs.rs, or the GitHub releases API on 2026-12-11 — not from training data. Per-item confidence is given in the tables; the few MEDIUM/LOW items are called out explicitly.

**Scope:** stack dimension only. Behaviour of the existing Go daemon is documented in `PROJECT.md` and was not re-researched. Crate versions, feature flags, and version-pairing constraints *were* verified because they are the things that break a port.

---

## Recommended Stack

### Core Technologies

| Technology | Version | Purpose | Why Recommended | Conf. |
|---|---|---|---|---|
| Rust | **1.100.1** (stable, 2026-11-25), **edition 2024** | Language / toolchain | Current stable. Edition 2024 is required by `askama` 0.16, `askama_web` 0.16, `argon2` 0.6 and `serde-saphyr` 3.0 (all MSRV ≥ 1.85); `rcgen` 0.14 and `cargo-zigbuild` 0.24 need 1.88. Pin the toolchain in `rust-toolchain.toml`. | HIGH |
| `tokio` | **1.54.1** | Async runtime | The only runtime the axum/tower/tracing ecosystem actually targets. `async-std` is explicitly "Deprecated in favor of `smol`" on crates.io; `smol` 2.0.2 exists but has no axum/tower-http integration story. Use `rt-multi-thread` with `worker_threads = 2` (see *Async runtime*). | HIGH |
| `axum` | **0.8.9** | HTTP framework | Latest 0.8.x (no 0.9 exists). Tower-native, so `tower-http`'s CSRF/trace/limit layers, `tower-sessions`, and `tower_governor` all compose without adapters. Path syntax is `/{id}` (0.8 change). | HIGH |
| `tower` / `tower-http` | **0.5.3** / **0.7.1** | Middleware | `tower-http` 0.7 is the release that added the `csrf` module (a port of Go 1.25's cross-origin protection) — see *Auth, sessions, CSRF*. Note axum 0.8.9's own *optional* `tower-http` dep is `^0.6.8`; that feature is private-docs-only, so depending on `tower-http = "0.7"` yourself is correct and causes no duplicate-version conflict. | HIGH |
| `axum-server` | **0.9.2** | HTTP/HTTPS server with graceful shutdown | axum 0.8 has no built-in TLS listener; `axum-server` is the standard answer and exposes `Handle` for graceful shutdown — required here because shutdown must hand fans back to the iDRAC. Use it for the plain-HTTP loopback path too so both paths share one shutdown implementation. | HIGH |
| `rustls` | **0.23.49** (stable; `0.24.0-dev.3` exists — do not chase it) | TLS | Pure-Rust TLS; no OpenSSL, so the binary stays static. **Must** be declared `default-features = false, features = ["ring", "std", "tls12", "logging"]` — rustls' default feature set pulls `aws-lc-rs` (CMake + NASM + a C toolchain), which is the single most common reason a Rust musl build fails in CI. | HIGH |
| `tokio-rustls` | **0.26.6** | Async TLS streams | Pulled in by `axum-server` already (with `default-features = false`); you rarely name it. | HIGH |
| `rcgen` | **0.14.12** | Self-signed certificate generation | Exactly the "auto-generated self-signed cert" requirement. Default features are `["crypto", "pem", "ring"]` — already ring-backed, so it matches the rustls choice and needs no extra config for musl. | HIGH |
| `askama` + `askama_web` | **0.16.1** / **0.16.0** (`axum-0.8` feature) | HTML templating | Compile-time, type-checked, zero runtime template parsing, auto HTML-escapes by file extension (`.html`). Has `{% extends %}` / `{% block %}` / `{% include %}` / `{% macro %}` + custom filters via a `filters` module — a direct structural match for the Go `layout.html` + `partials.html` + per-page template set. `askama_axum` is **removed** (crates.io shows `0.5.0+deprecated`); `askama_web` is its replacement. | HIGH |
| `rust-embed` | **8.14.0** | Embedded static assets | Compile-time embedding, the direct analogue of `//go:embed static/*`. Actively maintained (2026-11-11). Serve it through your own ~30-line handler (see *Embedded assets*) rather than `axum-embed` 0.1.0, which has not been touched since 2023. | HIGH |
| `yaml_serde` | **0.10.7** | YAML (de)serialization | **This is the live replacement for the archived `serde_yaml`.** Published by the official YAML GitHub org (`github.com/yaml/yaml-serde`), maintained by Ingy döt Net, drop-in compatible via `serde_yaml = { package = "yaml_serde", version = "0.10" }`. See *YAML* for the full analysis and the rejected alternatives. | HIGH |
| `serde` / `serde_json` | **1.0.230** / **1.0.157** | Serialization | Non-negotiable. `serde_json` for `status.json` and the `/api/*` payloads. | HIGH |
| `tower-sessions` | **0.15.0** (`memory-store` feature) | Session-cookie auth | Session ID in a cookie, data in a pluggable store. `MemoryStore` is right for a single-process daemon. Cookie defaults are already secure-leaning (`HttpOnly=true`, `SameSite=Strict`, `Secure=true`) — but `Secure=true` must be overridden on the plain-HTTP loopback path (see *Auth, sessions, CSRF*). | HIGH |
| `argon2` | **0.6.0** | Password hashing | Argon2id via RustCrypto; default features include `password-hash`, so `argon2::password_hash::{PasswordHash, PasswordVerifier}` comes with it. Hash/verify must run under `spawn_blocking`. | HIGH |
| `tracing` + `tracing-subscriber` | **0.1.44** / **0.3.23** | Structured logging | The ecosystem default; axum, tower-http and tokio all emit `tracing` spans, so request tracing comes free. Map `logging.level` from `config.yaml` to a `LevelFilter` (see *Logging* — skip `env-filter` to save binary size). | HIGH |
| `clap` | **4.6.10** (derive) | CLI | Subcommands + derive macros cover the eight verbs. Needs a small argv shim for Go `flag`-package parity — see *CLI parity* under *What NOT to Use*. | HIGH |

### Supporting Libraries

| Library | Version | Purpose | When to Use | Conf. |
|---|---|---|---|---|
| `humantime` | 2.4.0 | Duration parsing | Always — `config.yaml` uses Go duration strings (`5s`, `15m`, `90s`). Pair it with a custom `Duration` newtype (below); do not use `humantime-serde`'s *serializer*. | HIGH |
| `time` | 0.3.55 | Timestamps / formatting | Always. Already in the dependency tree via `tower-sessions` (`^0.3.29`) and `rcgen` (`^0.3.6`), so it costs ~nothing. Prefer over `chrono` and `jiff` on binary-size grounds. | HIGH |
| `regex` | 1.13.2 | Sensor `match` / `sensor_overrides` patterns | Always. Go's `regexp` is RE2 and supports Unicode classes; `regex-lite` 0.1.9 does **not** (no `\p{…}`), so a `regex-lite` build would turn an existing valid `config.yaml` into a startup failure. See *What NOT to Use*. | MEDIUM |
| `tempfile` | 3.27.0 | Atomic writes | Always — `config.yaml`, `inventory.yaml`, `status.json` must be written temp-then-`persist()` so a crash mid-write cannot truncate operator config. | HIGH |
| `thiserror` / `anyhow` | 2.0.21 / 1.0.105 | Error types | `thiserror` for library modules (typed errors the control loop can branch on); `anyhow` only at the `main`/CLI boundary. | HIGH |
| `tokio-util` | 0.7.20 (`rt` feature) | `CancellationToken` | Always — one token fans out shutdown to the control loop, the HTTP server and the subprocess waiters. *(Verify: `CancellationToken` sits behind tokio-util's `rt` feature.)* | MEDIUM |
| `rand` | 0.10.5 | Session/CSRF token entropy | Always. Note the 0.9→0.10 break: `rand_chacha` replaced by `chacha20`, `SeedableRng::from_os_rng` removed, edition 2024 / MSRV 1.85. Use `rand::rng()` + `Rng::fill`. | HIGH |
| `subtle` | 2.6.1 | Constant-time compare | Always — compare the submitted username in constant time, and run an Argon2 verify against a startup-generated dummy hash when the username is unknown (timing-oracle hygiene). | HIGH |
| `tower_governor` | 0.8.0 (`axum` feature) | Login rate limiting | Optional. Verified compatible with axum 0.8 / tower 0.5. A 20-line fixed-window limiter keyed on client IP is a defensible alternative for a single-credential LAN form; last release 2025-08. | MEDIUM |
| `hostname` | 0.4.2 | Self-signed cert SANs | Always — the generated cert needs the host's name plus the bind IP as SANs. | HIGH |
| `sd-notify` | 0.5.0 | systemd readiness / watchdog | Optional. Only if you move the unit from `Type=simple` to `Type=notify`; the current unit is `Type=simple`, so parity does not require it. | HIGH |
| `mime_guess` | 2.0.5 | Content-Type for embedded assets | Always (one CSS file today, more likely later). | HIGH |
| `tracing-journald` | 0.3.2 | Native journald fields | Skip in v1 — the existing unit appends stdout/stderr to `/var/log/dellfanctl/dellfanctl.log` via `StandardOutput=append:` and rotates with `copytruncate`. Plain `fmt` to stderr preserves that exactly. | HIGH |
| `command-group` | 5.0.1 | Kill whole process group on timeout | Optional hardening. `ipmitool` and `smartctl` do not fork, so plain `child.kill()` is sufficient; last release 2023-11. | MEDIUM |
| `rumqttc` | 0.25.1 | MQTT 3.1.1 **and** 5 | **Deferred milestone only** — the reason the port exists. Do not add to v1. | HIGH |

### Development Tools

| Tool | Version | Purpose | Notes |
|---|---|---|---|
| `cargo-nextest` | 0.9.152 | Test runner | Optional but nice; `cargo test` is fine. |
| `cargo-bloat` | 0.12.1 | Binary-size audit | Run it once the daemon builds; it is how you catch an accidental `reqwest`/`regex`/`chrono` in the tree. |
| `clippy` + `rustfmt` | bundled | Lint/format | Gate CI on `cargo clippy --all-targets -- -D warnings` and `cargo fmt --check`. |
| `insta` / `proptest` | 1.49.0 / 1.12.0 | Snapshot + property tests | `insta` for rendered-HTML and YAML round-trip goldens (cheap parity evidence for a port); `proptest` for the curve/ramp/smoothing arithmetic. |
| `axum-test` | 21.1.0 | HTTP integration tests | Drives the router without a socket; covers the auth/CSRF middleware ordering assertions. |
| `musl-tools` | apt | musl C toolchain | Needed for `ring`'s build script on `x86_64-unknown-linux-musl`. |
| `cargo-zigbuild` + `mlugg/setup-zig` | 0.24.1 / v2.2.1 | Alternative cross-build | Only if you want to avoid `apt install musl-tools` or need a pinned zig. Not required for a linux/amd64-only release. |

---

## Installation

```toml
# Cargo.toml — starting point. Feature names verified against crates.io metadata
# on 2026-12-11 except where marked "verify".

[package]
name = "dellfanctl"
version = "0.1.0"
edition = "2024"
rust-version = "1.88"

[dependencies]
# --- runtime + http -------------------------------------------------------
tokio        = { version = "1.54", default-features = false, features = [
                  "rt-multi-thread", "macros", "net", "time", "process",
                  "signal", "sync", "fs", "io-util"] }
axum         = { version = "0.8", default-features = false, features = [
                  "form", "http1", "json", "query", "tokio", "tracing"] }
tower        = { version = "0.5", default-features = false, features = ["util"] }
tower-http   = { version = "0.7", default-features = false, features = [
                  "csrf", "trace", "limit", "set-header", "timeout", "catch-panic"] }
axum-server  = { version = "0.9", default-features = false, features = ["tls-rustls-ring"] }

# --- tls ------------------------------------------------------------------
rustls       = { version = "0.23", default-features = false, features = [
                  "ring", "std", "tls12", "logging"] }   # NEVER default features
rcgen        = "0.14"                                   # defaults = crypto + pem + ring

# --- templating + assets --------------------------------------------------
askama       = "0.16"
askama_web   = { version = "0.16", default-features = false, features = ["derive", "axum-0.8"] }
rust-embed   = "8.14"
mime_guess   = "2.0"

# --- config / serde -------------------------------------------------------
serde        = { version = "1.0", features = ["derive"] }
serde_json   = "1.0"
yaml_serde   = "0.10"
humantime    = "2.4"

# --- auth -----------------------------------------------------------------
tower-sessions = { version = "0.15", default-features = false, features = ["memory-store"] }
argon2         = "0.6"          # default features include password-hash
subtle         = "2.6"
rand           = "0.10"
tower_governor = { version = "0.8", default-features = false, features = ["axum"] }  # verify

# --- ops ------------------------------------------------------------------
tracing            = "0.1"
tracing-subscriber = { version = "0.3", default-features = false, features = [
                        "fmt", "ansi", "std"] }   # + "json" if logging.format: json
clap          = { version = "4.6", features = ["derive"] }
thiserror     = "2.0"
anyhow        = "1.0"
tokio-util    = { version = "0.7", default-features = false, features = ["rt"] }  # verify
time          = { version = "0.3", default-features = false, features = ["std", "formatting", "macros"] }
regex         = "1.13"
tempfile      = "3.27"
hostname      = "0.4"
sd-notify     = "0.5"

[profile.release]
opt-level     = "z"      # the control loop is arithmetic on ~dozens of sensors; "z" is fine
lto           = "fat"
codegen-units = 1
strip         = "symbols"
# NO panic = "abort" — see "What NOT to Use".
```

---

## Decision Detail

### Async runtime

`tokio` 1.54.1 with an explicit feature list rather than `features = ["full"]` — `full` drags in `parking_lot`, `io-std`, and the whole signal/process/fs surface whether or not you use it. Build the runtime explicitly rather than via `#[tokio::main]` so you can set the worker count:

- **`worker_threads = 2`**, not the default (= CPU count). This is an appliance daemon on headless NAS hardware; the workload is one poll loop, a handful of subprocess waits, and a few HTTP requests per minute. Two workers keeps RSS and scheduler overhead down while still isolating the control loop from a slow request. Make it overridable from config.
- `current_thread` is viable (all I/O here is genuinely async) but then every blocking call — Argon2 verify, config/inventory file writes, `smartctl` output parsing of a large blob — must go through `spawn_blocking` or it stalls the fan loop. Two workers is the cheaper correctness story. **Confidence: MEDIUM** (a judgement call, not a verified fact).

### HTTP framework

`axum` 0.8.9 + `tower-http` 0.7.1. `actix-web` 4.22.0 is actively maintained and fast, but it has its own middleware system and therefore cannot use `tower-http`'s `CsrfLayer`, `tower-sessions`, or `tower_governor` without adapters — for a project whose *point* is a reworked security posture, that is a decisive argument against it.

Middleware order matters and is easy to get wrong; the intended stack, outermost first:

1. `TraceLayer` (request spans)
2. `CatchPanicLayer` (a handler panic becomes 500, not a dead daemon)
3. `RequestBodyLimitLayer` (bound form/JSON body size — the UI is LAN-exposed)
4. `CsrfLayer` (cross-origin rejection on state-changing methods)
5. `SessionManagerLayer` (session cookie)
6. your `require_session` middleware
7. `SetResponseHeaderLayer` for `X-Frame-Options: DENY`, `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer`, `Cache-Control: no-store`, and a CSP (audit the ported templates for inline `<script>`/`<style>` before tightening the CSP — the Go UI uses a single `style.css`, so a `default-src 'self'` policy is plausibly achievable; **verify during the port**).

**Do not set HSTS by default.** Browsers ignore HSTS for IP-address hosts, and pinning a self-signed cert via HSTS strands the operator. **Confidence: MEDIUM** on browser behaviour specifics; HIGH on "don't ship it by default".

### HTML templating

`askama` 0.16.1. The Go UI is five pages built from `layout.html` + `partials.html` + one page template each, with eight custom template funcs (`fmtFloat`, `fmtPct`, `join`, `classes`, `modeLabel`, `modeClass`, `curveText`). Askama maps this cleanly:

- `layout.html` → base template with `{% block %}`s; each page does `{% extends "layout.html" %}`.
- `partials.html` → `{% include %}` or `{% macro %}`.
- The eight Go funcs → an Askama `filters` module (or plain methods on the template struct).

Two real porting costs, both acceptable:

- **Askama is typed and compile-time.** Every field a template touches must exist on the template struct with a known type. The Go `pageData` struct maps 1:1, so this is mostly mechanical.
- **Templates that Go tolerated at runtime now fail the build.** That is a feature for a safety-critical daemon — a template typo cannot reach production.

`minijinja` 3.1.0 (actively maintained, Jinja2-compatible, runtime-loaded) is the right choice *only* if you need runtime-loaded templates, which you do not. `tera` 2.4.0 also works but is heavier at runtime and its 2.x line is newer/less settled. `maud` 0.27.0 (macro-based, no template files) is the smallest binary but forces a full rewrite of the HTML into Rust and loses the "diff the template against the Go original" reviewability that makes this port auditable.

### Embedded static assets

`rust-embed` 8.14.0 with `#[folder = "static/"]`, served by your own handler. Two options:

- **Recommended:** a ~30-line axum handler that looks the path up in the `RustEmbed` type, sets `Content-Type` from `mime_guess`, and sets a strong `ETag` + `Cache-Control`. Exact control over headers, no extra layers.
- **Alternative:** `tower-http` 0.7 added an `fs::Backend` trait and strong-`ETag`/`If-None-Match` support to `ServeDir`, so `ServeDir::with_backend(...)` over an embedded backend gets you 304/Range handling for free. More machinery; worth it only if the asset set grows.

The repo currently has exactly one static file (`static/style.css`). If it stays that way, `include_bytes!("static/style.css")` is the smallest and simplest thing that works — but `rust-embed` costs almost nothing and avoids a rewrite when a second asset appears. **Do not use `axum-embed` 0.1.0** (last release 2023-12) or `include_dir` 0.7.4 (last release 2024-06) — both stale relative to axum 0.8.

### YAML — the archived-`serde_yaml` question

`serde_yaml` 0.9.34+deprecated was archived in March 2024. As of 2026-12-11 the live options are:

| Crate | Version | Last release | Serde? | Verdict |
|---|---|---|---|---|
| **`yaml_serde`** | **0.10.7** | 2026-08-18 | Yes, drop-in | **Recommended.** "serde_yaml maintained by The YAML Organization", repo `github.com/yaml/yaml-serde`, published by Ingy döt Net. Seven releases since 2026-01-24, ~8.2M recent downloads. Backend is `libyaml-rs` 0.3 (the maintained successor to `unsafe-libyaml`), deps are just `serde` + `indexmap` + `itoa` + `ryu`. MSRV 1.82. API verified to include `Value`, `Mapping`, `from_str`, `from_reader`, `to_string`, `to_writer`, `Error`, and a `value` module — i.e. full `serde_yaml` surface. |
| `serde-saphyr` | 3.0.0 | 2026-12-06 | Yes, new API | Strong runner-up. Pure Rust (`granit-parser` 3.0.1), explicitly designed not to panic on malformed YAML, best-in-class error reporting, 44 releases, ~30M downloads. But: single maintainer, edition 2024 / MSRV 1.89, 835 KB crate source, and a *different* API — you would hand-write the (de)serialization surface. Worth it if "operator hand-edits config and the parser must never panic" becomes a hard requirement. |
| `yaml-rust2` | 0.13.2 | 2026-11-21 | **No** | Actively maintained YAML 1.2 parser, but no serde integration — you'd hand-write every field. Wrong shape for a 470-line config struct. |
| `serde_yaml_ng` | 0.10.0 | 2024-05-26 | Yes | Stale fork. No. |
| `serde_norway` | 0.9.42 | 2024-12-21 | Yes | Stale fork. No. |
| `serde_yml` | 0.0.13 | 2026-05-27 | Yes | Self-described "DEPRECATED — unmaintained". No. |
| `saphyr-serde` | 0.0.0 | 2024-04-02 | — | Placeholder/squatted name (1,700 downloads, version 0.0.0). Avoid. |
| `serde_yaml` | 0.9.34+deprecated | 2024-03-25 | Yes | Archived. Do not start a new project on it. |

**Recommendation: `yaml_serde` 0.10.7.** For a port whose hard requirement is "existing `config.yaml` and inventory files load unchanged at cutover", a drop-in fork of the exact crate whose semantics the Go daemon's YAML behaviour most closely resembles is the lowest-risk choice, and the stewardship (official YAML org) plus release cadence make it a safe five-year bet. Trade-off to accept consciously: its parser is a c2rust-transpiled libyaml, so it carries `unsafe` code that `serde-saphyr` does not. For a config file read at startup and written only by the daemon itself, that is an acceptable exposure. **Confidence: HIGH** on facts, **MEDIUM** on the "five-year bet" judgement.

### Config compatibility details (these are where a port silently breaks)

1. **Durations.** Go's `time.ParseDuration` accepts `5s`, `15m`, `90s`, `1h30m`, `1.5s`, and a bare `0`. `humantime::parse_duration` (2.4.0, verified in source) accepts fractional values, concatenated unit pairs, and a *superset* of units (`ns`, `us`/`µs`, `ms`, `sec`, `min`, `hours`, `days`, `weeks`, `months`, `years` plus variations), but **requires a unit** and **rejects a leading sign**. So:
   - Read with `humantime::parse_duration`.
   - **Write with a custom Go-style formatter** (`15m0s`, `5s`, `1m30s`, `0s`) so a UI save does not churn every duration in the operator's config file. `humantime-serde` 1.1.1 serialises via `humantime::format_duration`, which emits space-separated `1h 30m` — different style, same meaning. A ~40-line `Duration` newtype with hand-written `Serialize`/`Deserialize` is the right call.
   - Edge case to handle or explicitly reject: a bare `0` duration. **Confidence: MEDIUM** — verify Go 1.24's `ParseDuration` special case against source during implementation; the fix is one `if s == "0"` branch either way.

2. **Exporter blocks must parse-and-warn, not fail.** `mqtt`, `zabbix`, `prometheus`, `statsd` must be tolerated. Serde ignores unknown fields silently by default, which fails the requirement (no warning). Two workable shapes:
   - `#[serde(flatten)] unknown: BTreeMap<String, yaml_serde::Value>` on the top-level config struct only, then warn for each key in a known-deferred set. Caveats: `flatten` cannot be combined with `deny_unknown_fields`, and it buffers the document through `Content` — fine here because the config has no non-string map keys and no integers outside `i64`/`f64` range.
   - Two-pass: `from_str::<yaml_serde::Value>`, check the deferred keys, then `Value::deserialize` into the typed config. Cleaner separation, but you lose line/column numbers in deserialization errors.
   Recommend the `flatten` approach so operator-facing parse errors keep their positions.

3. **Go `omitempty` → `skip_serializing_if`.** The Go config uses `omitempty` on `occurrence`, `ipmi_name`, `device`, `device_type`, `model`, `serial`, `entity`, `disabled`, `warn_c`, `crit_c`, `min_rpm`, `match`, `classes`, `sensor_ids`, and the `on_*_cmd` fields. Each needs an explicit `#[serde(skip_serializing_if = "…")]` with an `is_zero`-style predicate, or the first UI save will start emitting `occurrence: 0` / `warn_c: 0` everywhere. This is mechanical but easy to miss one.

4. **Whitespace churn on rewrite.** Go's `yaml.v3` indents sequence items under their key; serde-family emitters do not. A saved `config.yaml` will show a large whitespace-only diff. It still loads, but operators with config in git will notice. Decide deliberately: accept it and document it, or keep the daemon's write path emitting 4-space-indented sequences. **Confidence: MEDIUM** (behaviour is certain; whether it matters is a product call).

### TLS, including self-signed certificates

- **Server:** `axum-server` 0.9.2 with the **`tls-rustls-ring`** feature (not `tls-rustls`, which enables `rustls/aws-lc-rs`). `RustlsConfig::from_pem_file` / `from_pem` set the `h2` + `http/1.1` ALPN protocols for you; `RustlsConfig::from_config` does **not** — if you build a `ServerConfig` by hand you must set `alpn_protocols` yourself. `reload_from_pem_file` gives you cert hot-reload for free, which is worth wiring up for operator-supplied certs.
- **Crypto provider:** `ring` (rustls `ring` feature, `tokio-rustls` `ring` feature). `ring` 0.17.14's last release was 2025-03-11, which is a legitimate concern for a security-sensitive component; `aws-lc-rs` 1.19.0 (2026-10-28) is more actively maintained but needs CMake/NASM and adds meaningful binary size. Because rustls 0.23 makes the provider swappable (`CryptoProvider::install_default`), start with `ring` for build simplicity and static-binary size, and keep the switch to `aws-lc-rs` as a documented three-line change. **Confidence: MEDIUM** on the maintenance-cadence trade-off; HIGH on the mechanics.
- **Self-signed generation:** `rcgen` 0.14.12.
  - `CertificateParams::new(vec![...])` maps each string to `SanType::IpAddress` if it parses as an `IpAddr`, else `SanType::DnsName` (verified in source). So pass `["localhost", "<hostname>", "127.0.0.1", "::1", "<bind-ip>"]` and you get correct IP + DNS SANs.
  - `KeyPair::generate()` produces **ECDSA P-384 / SHA-384** by default; `generate_for(&PKCS_ECDSA_P256_SHA256)` if you want P-256. RSA key generation is **only** available under rcgen's `aws_lc_rs` feature — another reason the ring default is the coherent choice.
  - **Override the validity window.** `CertificateParams::default()` sets `not_before = 1975-01-01` and `not_after = 4096-01-01`. Ship an explicit `not_before = now - 1 day`, `not_after = now + N years` (configurable), and warn when an auto-generated cert is within 30 days of expiry.
  - Persist the generated cert + key (mode `0600`, root-owned) next to the config so a restart does not invalidate a browser-pinned exception; regenerate only when missing or expired.
- **Fail-closed startup check** (requirement): refuse to start if the resolved bind address is non-loopback and any of {TLS cert/key, username, password hash} is missing. Do this check *before* binding, and log the specific missing item. Treat `0.0.0.0` and `::` as non-loopback; treat `127.0.0.0/8` and `::1` as loopback.

### Auth, sessions, CSRF, and Origin/Referer

- **Sessions:** `tower-sessions` 0.15.0 + `MemoryStore`. Cookie defaults verified: `HttpOnly=true`, `SameSite=Strict`, `Secure=true`, `Path=/`, `Expiry=None` (browser-session cookie; server-side default expiry two weeks).
  - **`with_secure(tls_enabled)` is mandatory.** The default `Secure=true` will break the plain-HTTP `127.0.0.1` path in some browsers. Set it from the resolved TLS state, not from a default.
  - Keep `SameSite=Strict` and `HttpOnly=true`.
  - Set `Expiry::OnInactivity(...)` (e.g. 12 h) plus `with_always_save(true)` so the idle window slides; run `MemoryStore::continuously_delete_expired` on an interval so expired records do not accumulate.
  - **Regenerate the session ID on successful login** (session-fixation defence). *Verify the exact tower-sessions API for id cycling at implementation time.* **Confidence: MEDIUM.**
  - `MemoryStore` means every daemon restart logs operators out. Acceptable for an appliance; document it.
  - Optionally enable the `signed`/`private` cookie features as defence-in-depth. Not required: the cookie carries only an opaque i128 session ID.
- **Credentials:** single username + Argon2id PHC hash in `config.yaml` (`password_hash`), plus a `dellfanctl hash-password` verb so operators never hand-write a PHC string. Accept a plaintext `password` field for ergonomics but hash it at startup and warn. Verify under `spawn_blocking`; run a verify against a startup-generated dummy hash when the username does not match.
- **CSRF — two layers, both recommended:**
  1. **`tower_http::csrf::CsrfLayer`** (new in tower-http 0.7.0, feature `csrf`, zero extra deps). It implements the scheme Go 1.25 introduced and Filippo Valsorda described: allow `GET`/`HEAD`/`OPTIONS`; allow `Sec-Fetch-Site: same-origin|none`; allow an `Origin` byte-for-byte matching a trusted origin; otherwise fall back to `Origin`-authority vs effective-`Host` matching. Rejections are 403 with a `ProtectionError` in the response extensions. **This is the Origin/Referer-validation requirement, and it is the direct Rust analogue of what a Go 1.25 daemon would get for free.**
     - **Critical caveat:** the layer *allows* requests with neither `Sec-Fetch-Site` nor `Origin`. That is correct for a general-purpose web app but is **not fail-closed**. Since this API is UI-only by design (no scripted clients), add your own small rule on state-changing methods: **require** `Origin` or `Sec-Fetch-Site` to be present, and reject when absent. This is the single most important security detail in this section.
     - Deployment caveat from the docs: the layer trusts whatever `Origin`/`Host` reach it, so a reverse proxy that rewrites `Host` silently degrades it. Document "no reverse proxy in front of the UI" or "forward `Origin` and `Host` unchanged".
  2. **A session-bound CSRF token in a custom request header** (e.g. `X-CSRF-Token`) on every `/api/*` mutation. Browsers cannot set a custom header cross-origin without triggering a CORS preflight, and this server sends no CORS headers — so the header requirement alone makes cross-origin API abuse impossible. The UI's fetch calls must send it; that is a small, mechanical change.
- **"HTTP API reachable only through an authenticated UI session":** put `/api/*` behind the *same* `require_session` middleware as the pages, and ship no other auth path. No bearer tokens, no `?token=`, no API keys. Verify with an explicit test that `/api/state` returns 401/redirect without a session cookie.
- **Do not use `axum-csrf` 0.12.0.** Its docs.rs build for 0.12.0 **fails** (last successful build 0.11.0), its README still shows `axum::Server` (removed in axum 0.7) and pins `axum_csrf = "0.11.0"`, and its model requires calling `token.verify()` inside each handler — a per-handler opt-in that fails *open* the moment someone forgets. `CsrfLayer` is layer-level and cannot be forgotten.

### Subprocess execution with timeouts

Direct `tokio::process::Command`, not a wrapper crate. The Go original is 43 lines (`internal/execx`); the Rust equivalent is about the same size and you want exact control:

- `tokio::process::Command::new(bin).args(args).stdin(Stdio::null()).stdout(Stdio::piped()).stderr(Stdio::piped()).kill_on_drop(true)`.
- Wrap `child.wait_with_output()` in `tokio::time::timeout(d, …)`. On `Elapsed`, `child.kill().await` **and then `child.wait().await`** to reap — `kill_on_drop` alone sends SIGKILL but does not guarantee reaping, and a zombie per timeout will accumulate on a long-running daemon.
- Distinguish timeout from non-zero exit in the error type, and include trimmed stderr in the message — the Go version does exactly this and `internal/ipmi` / `internal/smart` parse errors depend on it.
- **Never use `std::process::Command` on the async runtime** — a hung `smartctl` on a spun-down disk would block a worker thread for the full timeout. If you must, use `spawn_blocking`.
- Bound output size: `smartctl -a` on a large array is not huge, but cap captured stdout/stderr (e.g. 1 MiB) so a misbehaving binary cannot exhaust memory.
- Set an explicit environment: do not inherit the daemon's env into `ipmitool`/`smartctl` blindly; pass through only what is needed. The `on_fallback_cmd` hooks intentionally use `/bin/sh -c` with four `DELLFANCTL_*` vars — keep that contract exactly.
- Optional: `command-group` 5.0.1 if you want the whole process group killed. Not needed for these two binaries.

### Structured logging

`tracing` 0.1.44 + `tracing-subscriber` 0.3.23.

- **`fmt` layer to stderr, plain text by default.** The systemd unit does `StandardOutput=append:%L/dellfanctl/dellfanctl.log` and logrotate uses `copytruncate`; plain text preserves that exactly and stays greppable by operators on a headless box.
- **Map `logging.level` from `config.yaml` to a `LevelFilter`** and skip the `env-filter` feature (it pulls `matchers` + `regex` for a binary-size cost this daemon does not need). If you want a `RUST_LOG` override for debugging, enable `env-filter` and accept the cost.
- Offer `logging.format: json` (enable `tracing-subscriber`'s `json` feature) as an opt-in for operators who ship logs somewhere. Not the default.
- Use `#[instrument]` spans on the control-loop tick and on each subprocess call so a fallback event carries the sensor/reason context the Go daemon logs.
- **Never log the password, password hash, session ID, or TLS private key.** Add a test that asserts a redacted render of the config.

### Static musl cross-compilation

Target `x86_64-unknown-linux-musl`. For a linux/amd64-only release, the simplest CI recipe is:

```bash
rustup target add x86_64-unknown-linux-musl
sudo apt-get update && sudo apt-get install -y musl-tools   # musl-gcc for ring's build script
cargo build --release --target x86_64-unknown-linux-musl
```

- musl targets are static by default; `-C target-feature=+crt-static` is implied but harmless to state explicitly.
- **`ring` builds cleanly with `musl-gcc`; `aws-lc-rs` needs CMake and is the usual cause of musl build failures.** This is why the rustls feature selection above is not optional.
- `cargo-zigbuild` 0.24.1 + `mlugg/setup-zig@v2.2.1` is the alternative when you cannot `apt install` or need a pinned libc/compiler. `cross` 0.2.5 (Docker-based) also works but adds a container layer for no benefit here.
- Reproducibility: Go used `-trimpath`; the Rust equivalent is `RUSTFLAGS="--remap-path-prefix=$PWD=/build"`.
- Version stamping: Go used `-ldflags -X …/version.Version=$TAG`. In Rust, a 10-line `build.rs` that reads `DELLFANCTL_VERSION` from the environment and emits `cargo:rustc-env=` is enough — avoid `vergen` for a one-variable need. Keep `dellfanctl version` output byte-identical (`dellfanctl <version>`).

### Small-binary crate discipline

Beyond the release profile, these choices are what actually keep the binary small:

| Choice | Saves |
|---|---|
| `rustls` + `ring` instead of `openssl`/`native-tls` | Removes a dynamic-link dependency entirely — this is what makes "static" possible at all. |
| `rustls` `ring` instead of `aws-lc-rs` | Substantial (aws-lc-rs is a large C library). |
| `time` (already in tree) instead of `chrono`/`jiff` | A whole date library. |
| No `reqwest` / `hyper` client in the daemon | v1 has **no outbound HTTP** (exporters deferred). A `reqwest` dependency is the most common accidental bloat. Keep it dev-only if tests need it. |
| `tracing-subscriber` without `env-filter` | `matchers` + `regex` for filter parsing. |
| `yaml_serde` (libyaml-rs) instead of `serde-saphyr` | serde-saphyr's pure-Rust parser is larger. |
| Default allocator (no `mimalloc`/`tikv-jemallocator`) | An allocator swap is a size *increase* and buys nothing at this request rate. |
| `askama` (compile-time) instead of `tera`/`minijinja` | No runtime template parser or template-loading machinery. |

Measure with `cargo-bloat --release --crates` once the daemon builds; treat any crate above ~5% of the binary as a review item.

### Deployment stack (port of the existing artifacts)

| Artifact | Recommendation |
|---|---|
| **systemd unit** | Port as-is (`Type=simple`, `Restart=on-failure`, `RestartSec=5`, `TimeoutStopSec=15`, `LogsDirectory=dellfanctl`, `StandardOutput=append:…`). Keep `TimeoutStopSec=15` — the shutdown path must finish the iDRAC revert. Optionally add `sd-notify` and `Type=notify` later; not needed for parity. |
| **Docker image** | Multi-stage: builder `rust:1.100-trixie` (add musl target + `musl-tools`) → runtime `debian:trixie-slim` with `ipmitool smartmontools ca-certificates procps`, unchanged `VOLUME /etc/dellfanctl`, unchanged `ENTRYPOINT`/`CMD`. **Do not use `FROM scratch`** — the daemon needs `ipmitool`/`smartctl` at runtime and `/bin/sh` for `on_*_cmd` hooks. **Prefer Debian over Alpine** for the runtime: TrueNAS SCALE is Debian-based, Debian's `ipmitool`/`smartmontools` are the best-tested combination, and a static musl binary runs fine inside Debian (so you get one libc to reason about, not two). Alpine 3.25 is current if you disagree. |
| **TrueNAS catalog entry** | Port `app.yaml`, `ix_values.yaml`, `questions.yaml`, `templates/docker-compose.yaml`, `item.yaml`, `app_versions.json`, `icon.svg` unchanged in shape; update the image reference and version. The repo vendors `templates/library/base_v2_3_4` — **re-validate that against the current `truenas/apps` library version before publishing.** **Confidence: LOW** (not verified; it is a catalog-template question, not a Rust-stack question). |
| **`install.sh`** | Port nearly verbatim: it downloads the release binary + `.sha256` and verifies. The static musl binary removes any glibc-version guard that may exist. Keep the checksum verification and the `install-service` invocation. |
| **GitHub Actions release** | Keep the existing shape and action majors (already current): `actions/checkout@v7` (7.0.1), `softprops/action-gh-release@v3` (3.0.5), `docker/setup-buildx-action@v4` (4.4.1), `docker/login-action@v4` (4.8.0), `docker/build-push-action@v7` (7.4.0). Replace `actions/setup-go@v7` with `dtolnay/rust-toolchain@stable` (`targets: x86_64-unknown-linux-musl`), add `Swatinem/rust-cache@v2` (2.9.3), add `musl-tools`, and replace `go vet && go test` with `cargo fmt --check && cargo clippy --all-targets -- -D warnings && cargo test`. Keep the `sha256sum` + `sha256sum -c` steps and the `dist/dellfanctl-linux-amd64` asset names — `install.sh` depends on them. Optional: `taiki-e/upload-rust-binary-action@v1` (1.30.2) replaces the hand-rolled build/checksum/upload steps. |

### Plugin boundary for the deferred exporters

Crate-level implications of "exporters become configurable drop-ins later":

- **No dynamic loading.** `libloading`/`dlopen` would break the static-binary goal, add `unsafe`, and complicate the Docker/TrueNAS story. In-tree, compile-time registration only.
- **Prefer enum dispatch over `dyn Trait` + a registry crate.** With ~5 sinks, `enum Sink { None, Mqtt(..), Zabbix(..), Prometheus(..), Statsd(..) }` built from the config enum keeps static dispatch, zero vtable overhead, and a small binary. The `inventory` crate's link-time registration is not worth its dependency for five entries.
- **Ship the trait and the `Noop` implementation in v1** so the control loop already calls `sink.publish(&snapshot).await` and the v1 `Sink::None` arm is a literal no-op. That is what makes the later milestone additive rather than a refactor.
- **Keep the config schema for the deferred blocks in v1** (parsed, warned, ignored) — that is the cutover-compatibility requirement and it is also what lets the later milestone add sinks without a config migration.
- When exporters land: `rumqttc` 0.25.1 for MQTT (covers both 3.1.1 and 5 — the stated reason for the port); Prometheus text exposition is ~100 lines and needs no crate; StatsD is a UDP datagram; Zabbix trapper protocol is a small hand-rolled framing job (do **not** pull a Zabbix crate without checking its maintenance status first — **Confidence: LOW**, not researched).

---

## Alternatives Considered

| Category | Recommended | Alternative | When the alternative is better |
|---|---|---|---|
| HTTP framework | `axum` 0.8.9 | `actix-web` 4.22.0 | If you need its raw throughput or its actor model. Not here — it cannot use `tower-http`'s `CsrfLayer` or `tower-sessions` without adapters. |
| Templating | `askama` 0.16.1 | `minijinja` 3.1.0 | If templates must be loaded or edited at runtime (operator-supplied themes). Not the case. |
| Templating | `askama` 0.16.1 | `maud` 0.27.0 | If you want the absolute smallest binary and are willing to lose template-file reviewability against the Go original. |
| YAML | `yaml_serde` 0.10.7 | `serde-saphyr` 3.0.0 | If "the YAML parser must never panic on operator input" becomes a hard requirement, or you want pure-Rust with no `unsafe`. |
| TLS provider | `rustls` + `ring` | `rustls` + `aws-lc-rs` 1.19.0 | If `ring`'s release cadence (last 2025-03) becomes a blocker, or you want FIPS. Costs CMake + NASM and binary size. |
| TLS server | `axum-server` 0.9.2 | hand-rolled `tokio-rustls` + `hyper-util` 0.1.22 | If you need per-connection TLS behaviour axum-server does not expose. You do not. |
| Sessions | `tower-sessions` 0.15.0 | `axum-login` 0.19.0 | If you had multiple users, roles, or OAuth. For one static credential it is pure overhead and couples you to its `AuthUser`/`AuthnBackend` traits. |
| Sessions | `tower-sessions` 0.15.0 | `tower-sessions-rusqlite-store` / `-file-store` | If sessions must survive a daemon restart. Not required; re-login after restart is fine. |
| CSRF | `tower-http` `CsrfLayer` + custom-header token | `axum-csrf` 0.12.0 | Never, for this project (see *What NOT to Use*). |
| Password hashing | `argon2` 0.6.0 | `bcrypt` 0.19.3 / `scrypt` 0.12.0 | If a NAS is so memory-constrained that Argon2id's default memory cost is a problem. Tune Argon2 params instead. |
| Async runtime | `tokio` 1.54.1 | `smol` 2.0.2 | If you were building without axum/tower. Not here. |
| Cross-build | `musl-tools` + rustup target | `cargo-zigbuild` 0.24.1 | If CI cannot install apt packages, or you need a pinned zig/libc. |
| Date/time | `time` 0.3.55 | `jiff` 1.1.1 | If you want its ergonomics and are willing to add a dependency that is not already in the tree. |
| Regex | `regex` 1.13.2 | `regex-lite` 0.1.9 | If you can prove no operator pattern uses Unicode classes, and you want the size back. |

---

## What NOT to Use

| Avoid | Why | Use Instead |
|---|---|---|
| **`panic = "abort"` in the release profile** | The single most dangerous "small binary" trick for *this* project. With `abort`, a panic anywhere — including a web-UI handler — kills the process without running the SIGTERM path, so the iDRAC is **never handed back to automatic** and the fans stay at the last manual speed. Also breaks `tower-http`'s `catch-panic` layer and `#[should_panic]` tests. | Keep the default `unwind`. Contain panics with `CatchPanicLayer` on the HTTP side, and supervise the control-loop task so a panicked tick triggers the safety fallback rather than silently stopping the loop. |
| **`serde_yaml`** (0.9.34+deprecated) | Archived since March 2024; no security or compatibility fixes will ever ship. | `yaml_serde` 0.10.7 |
| **`serde_yml`** (0.0.13) | Self-described "DEPRECATED — unmaintained". | `yaml_serde` 0.10.7 |
| **`serde_yaml_ng`** (0.10.0) / **`serde_norway`** (0.9.42) | Forks last released 2024-05 and 2024-12 respectively; no evidence of active maintenance. | `yaml_serde` 0.10.7 |
| **`saphyr-serde`** (0.0.0) | Placeholder name, 1,700 downloads, version 0.0.0. Not a real option. | `serde-saphyr` 3.0.0 (the real crate) or `yaml_serde` |
| **`axum-csrf`** (0.12.0) | docs.rs **fails to build** 0.12.0 (last good build 0.11.0); README documents the removed `axum::Server` API and pins 0.11.0; CSRF verification is a per-handler `token.verify()` call that fails **open** when omitted. | `tower_http::csrf::CsrfLayer` (layer-level, cannot be forgotten) + a custom-header token |
| **`axum-embed`** (0.1.0) | Last release 2023-12; predates axum 0.8. | `rust-embed` 8.14.0 + your own handler |
| **`askama_axum`** | Removed from askama in 0.13; crates.io shows `0.5.0+deprecated`. | `askama_web` 0.16.0 with the `axum-0.8` feature |
| **`openssl` / `native-tls` / `axum-server`'s `tls-openssl` feature** | Requires a dynamically linked or statically vendored OpenSSL; defeats the static-binary requirement and complicates musl. | `rustls` 0.23 + `axum-server` `tls-rustls-ring` |
| **`rustls` with default features** | Default features enable `aws-lc-rs`, which needs CMake/NASM and is the most common musl build failure. Feature unification means *one* crate anywhere in the tree depending on rustls with defaults pulls it in. | `rustls = { version = "0.23", default-features = false, features = ["ring","std","tls12","logging"] }` |
| **`regex-lite`** for operator-supplied `match` patterns | No Unicode classes (`\p{…}`). Go's `regexp` supports them, so a `regex-lite` build would reject a `config.yaml` that the Go daemon accepted — a cutover regression. | `regex` 1.13.2 |
| **`chrono`** | Extra dependency, larger than `time`, and `time` is already in the tree via `tower-sessions`/`rcgen`. | `time` 0.3.55 |
| **`reqwest` / any HTTP client in the daemon** | v1 makes no outbound HTTP requests. This is the most common accidental binary bloat in a Rust daemon. | Nothing. Dev-dependency only, if tests need it. |
| **`mimalloc` / `tikv-jemallocator`** | Increases binary size; buys nothing at this request rate. | Default allocator |
| **`libloading` / runtime plugin loading** | Breaks the static-binary goal, adds `unsafe`, complicates Docker/TrueNAS packaging. | In-tree enum dispatch + config-driven enable/disable |
| **`async-std`** (1.13.2) | crates.io description: "Deprecated in favor of `smol`". | `tokio` 1.54.1 |
| **`std::process::Command` on the async runtime** | A hung `smartctl` blocks a worker thread for the whole timeout, stalling the fan loop. | `tokio::process::Command` + `tokio::time::timeout` + `kill_on_drop` |
| **`clap` with default flag parsing, unmodified** | Go's `flag` package accepts `-config x`, `--config x`, and `-config=x`, and stops parsing at the first positional. clap accepts only `--config`, and allows interspersed flags/positionals. Existing scripts and muscle memory will break silently. | `clap` 4.6 derive + a small argv-normalisation shim that rewrites known single-dash long flags to `--`, and `disable_help_flag`/`arg_required_else_help` tuned to reproduce the Go exit codes (0 success, 1 runtime error, 2 usage error **or** inventory drift). |
| **HSTS on the web UI** | Ignored for IP hosts, and pinning a self-signed cert strands the operator. | Omit; rely on the fail-closed bind check. |
| **Bearer tokens / `?token=`** | Dropped outright per `PROJECT.md` — token-in-URL leaks into history, proxy logs and referrers. | Session cookie auth only |

---

## Stack Patterns by Variant

**If the operator keeps the UI on loopback (the default):**
- Plain HTTP, `axum_server::bind(addr)` (no TLS), `tower-sessions` with `with_secure(false)`.
- Still require username/password? The requirement only forces credentials for non-loopback. Recommend requiring them *always* when the UI is enabled — an authenticated local-only socket is still a privilege boundary on a multi-user box, and `ipmitool` access is root-equivalent. Make it configurable but default to on. **Confidence: MEDIUM** (a product decision the roadmap should settle explicitly).
- `CsrfLayer` + custom-header token still apply.

**If the operator binds non-loopback:**
- Refuse to start unless cert+key, username, and password hash are all present. Check before binding; log precisely what is missing.
- TLS on, `with_secure(true)`, `SameSite=Strict`, `HttpOnly=true`.
- Consider a short session inactivity expiry (e.g. 1–2 h) rather than the 12 h loopback default.
- Rate-limit the login route (`tower_governor` or a small hand-rolled limiter).

**If TLS uses an operator-supplied certificate:**
- `RustlsConfig::from_pem_file(cert, key)` (sets ALPN automatically) and wire `reload_from_pem_file` to a periodic check so a renewed cert is picked up without a restart.
- Validate the key file's permissions at startup and warn if group/world-readable.

**If TLS is auto-generated:**
- `rcgen` with explicit SANs (hostname + bind IP + `localhost` + `127.0.0.1` + `::1`) and an explicit validity window.
- Persist to disk (0600) next to the config; regenerate only when missing or near expiry; log the fingerprint so the operator can pin it.

**If a future milestone adds exporters:**
- Add `rumqttc` 0.25.1 for MQTT; hand-roll Prometheus text exposition, StatsD UDP, and Zabbix trapper framing.
- Extend the `Sink` enum; the control loop does not change.

**If a future milestone adds a second static asset or a JS bundle:**
- Move from the hand-rolled asset handler to `tower-http` 0.7's `ServeDir::with_backend` over a `rust-embed` backend for free 304/Range handling.

---

## Version Compatibility

| Package A | Compatible With | Notes |
|---|---|---|
| `axum` 0.8.9 | `tower` 0.5.2+, `http` 1.x, `hyper` 1.x, `axum-core` 0.5.x | axum 0.8 path syntax is `/{id}` (not `:id`). Its *optional* `tower-http` dep is `^0.6.8`, but that feature is private-docs-only — depend on `tower-http` 0.7 yourself. |
| `tower-http` 0.7.1 | `tower` 0.5, `http` 1.x, `tokio` 1.6+ | Breaking vs 0.6: no-op `tokio`/`async-compression` features removed; `compression` now returns 406 for `*;q=0` / `identity;q=0`; `services` rejects trailing-slash file paths with 404; `ServeDir` propagates expected FS I/O errors instead of 404. The `csrf` module is new in 0.7.0. |
| `axum-server` 0.9.2 | `axum` 0.8, `hyper` 1.4+, `tokio` 1.41+ | Depends on `rustls ^0.23` and `tokio-rustls ^0.26` with `default-features = false`, so `tls-rustls-ring` gives you ring-only TLS. |
| `rustls` 0.23.49 | `rustls-pki-types` 1.12+, `ring` 0.17 / `aws-lc-rs` 1.18 | `default = ["aws_lc_rs","logging","prefer-post-quantum","std","tls12"]`. `prefer-post-quantum` requires `aws_lc_rs`, so disabling defaults drops it. `0.24.0-dev.3` exists — do not use. |
| `tokio-rustls` 0.26.6 | `rustls` 0.23 | Default features include `aws_lc_rs`; axum-server already disables them. |
| `rcgen` 0.14.12 | `rustls-pki-types` 1.4+, `time` 0.3.6+, `yasna` 0.6 | Default features `["crypto","pem","ring"]`. RSA key generation requires the `aws_lc_rs` feature. |
| `tower-sessions` 0.15.0 | `tower-cookies` 0.11, `tower-sessions-core` `=0.15.0`, `time` 0.3.29+, `tokio` 1.32+ | Dev-depends on `axum` 0.8.1; use with axum 0.8. MemoryStore is behind the `memory-store` feature. |
| `axum-login` 0.19.0 | `tower-sessions` 0.15, `axum` 0.8.1 | Not recommended here; listed so the pairing is known if it is ever needed. |
| `askama` 0.16.1 | `askama_macros` `=0.16.1` | MSRV 1.88, edition 2024. Default features `["config","derive","std","urlencode"]`; `config` enables `askama.toml`. |
| `askama_web` 0.16.0 | `askama` 0.16, `axum-core` 0.5 (via the **`axum-0.8`** feature) | Feature names are framework-versioned: `axum-0.7` / `axum-0.8`. MSRV 1.88. |
| `yaml_serde` 0.10.7 | `serde` 1.0.195+, `indexmap` 2.2+, `libyaml-rs` 0.3 | MSRV 1.82, edition 2021. Drop-in for `serde_yaml` via `serde_yaml = { package = "yaml_serde", version = "0.10" }`. |
| `serde-saphyr` 3.0.0 | `granit-parser` 3.0.1 | MSRV 1.89, edition 2024. Only if you choose it over `yaml_serde`. |
| `argon2` 0.6.0 | `password-hash` 0.6 | MSRV 1.85, edition 2024. Default features `["alloc","getrandom","password-hash"]`. |
| `rand` 0.10.5 | `rand_core` 0.10, `getrandom` 0.4 | MSRV 1.85, edition 2024. 0.9→0.10 breaks: `rand_chacha`→`chacha20`, `SeedableRng::from_os_rng` removed, `choose_multiple`→`sample`. `axum-csrf` 0.12 already uses `rand ^0.10.3`. |
| `humantime` 2.4.0 | `humantime-serde` 1.1.1 (`humantime ^2.0`) | humantime-serde's *serialiser* emits space-separated units; use a custom newtype for Go-style output. |
| `clap` 4.6.10 | — | Parse errors exit 2 by default, matching the Go `flag` package's usage-error exit code. |
| Toolchain | Rust 1.100.1 | Every dependency MSRV (max: `serde-saphyr` 1.89, `rcgen`/`askama`/`askama_web`/`cargo-zigbuild` 1.88) is satisfied. |
| GH Actions | `actions/checkout` 7.0.1, `actions/upload-artifact` 7.0.2, `actions/download-artifact` 8.0.2, `softprops/action-gh-release` 3.0.5, `docker/build-push-action` 7.4.0, `docker/setup-buildx-action` 4.4.1, `docker/login-action` 4.8.0, `Swatinem/rust-cache` 2.9.3, `mlugg/setup-zig` 2.2.1, `taiki-e/upload-rust-binary-action` 1.30.2 | The existing workflow already uses checkout@v7, gh-release@v3, buildx@v4, login@v4, build-push@v7 — all current. `dtolnay/rust-toolchain` has no meaningful version tag (`v1`); use `@stable`. |
| Base images | `rust:1.100-trixie`, `debian:trixie-slim`, `alpine:3.25` | Debian 13 "trixie" is current stable; `bookworm` is oldstable. |

---

## Open Questions (resolve during planning, not during implementation)

1. **Does the UI require credentials on loopback too?** `PROJECT.md` only mandates them for non-loopback. Recommend always-on; needs an explicit decision. *(MEDIUM)*
2. **Session-ID cycling API in `tower-sessions` 0.15** — confirm the exact method for regenerating the session id on login. *(MEDIUM)*
3. **Go `ParseDuration` bare-`0` special case** — confirm against Go 1.24 source; add a fallback branch if a bare `0` can appear in any config. *(MEDIUM)*
4. **TrueNAS catalog `base_v2_3_4` currency** — re-validate against `truenas/apps`. *(LOW — not researched)*
5. **Zabbix sender crate** — not researched; hand-roll or evaluate at the exporter milestone. *(LOW)*
6. **CSP strictness** — depends on whether the ported templates contain inline scripts/styles. Audit before choosing the policy. *(MEDIUM)*
7. **`tokio-util` `rt` feature gating for `CancellationToken`**, and **`tower_governor`'s exact feature name** — confirm from `cargo add` output at implementation time. *(MEDIUM)*
8. **`ring` maintenance cadence** — monitor; the switch to `aws-lc-rs` is a three-line change if it becomes a blocker. *(MEDIUM)*

---

## Sources

All versions and feature flags below were fetched on **2026-12-11**.

- **crates.io API** (`/api/v1/crates/{name}`, `/versions/{v}/dependencies`, `/versions/{v}` feature maps) — authoritative current versions, MSRVs, editions, feature lists, and dependency constraints for every crate named above. HIGH.
- **docs.rs** — `tower-http` 0.7.1 `csrf` module (algorithm, allow rules, deployment caveat); `tower-sessions` 0.15.0 crate docs + `SessionManagerLayer` (cookie defaults: `HttpOnly=true`, `SameSite=Strict`, `Secure=true`, `Expiry=None`, two-week server-side default); `axum-server` 0.9.2 `RustlsConfig` (ALPN behaviour of `from_pem*` vs `from_config`, `Handle`, reload methods); `rcgen` 0.14.12 crate docs + `CertificateParams` + `KeyPair` (SAN string→IP/DNS mapping, `1975-01-01`…`4096-01-01` defaults, P-384 default key, RSA requires `aws_lc_rs`); `askama` 0.16.1 template-syntax book (extends/block/include/macro, filters, HTML escaping); `humantime` 2.4.0 `duration.rs` source (units, fractions, no sign, unit required); `axum-csrf` 0.12.0 (docs.rs build failure, stale README). HIGH.
- **tower-http CHANGELOG** (`github.com/tower-rs/tower-http`) — 0.7.0 `csrf` module, `fs::Backend`, strong-ETag `ServeDir`; 0.7.0/0.7.1 breaking changes. HIGH.
- **yaml/yaml-serde README** (`github.com/yaml/yaml-serde`) — "actively maintained fork of serde-yaml … by the official YAML organization", migration via package rename. HIGH.
- **crates.io search + `serde_yml` README** — the `serde_yml` deprecation notice and its "maintained alternatives" table; `serde-saphyr` / `granit-parser` / `yaml-rust2` / `yaml_serde` metadata. HIGH.
- **GitHub Releases API** — current tags for `actions/checkout`, `actions/upload-artifact`, `actions/download-artifact`, `softprops/action-gh-release`, `docker/build-push-action`, `docker/setup-buildx-action`, `docker/login-action`, `Swatinem/rust-cache`, `mlugg/setup-zig`, `taiki-e/upload-rust-binary-action`. HIGH.
- **static.rust-lang.org** `channel-rust-stable.toml` — Rust 1.100.1 (2026-11-25). HIGH.
- **Docker Hub API** — `rust:1.100-trixie`, `debian:trixie-slim`, `alpine:3.25` tag currency. HIGH.
- **rust-random/rand CHANGELOG** — 0.10.0 breaking changes. HIGH.
- **Repository files** (read-only, for grounding only): `PROJECT.md`, `config.example.yaml`, `internal/execx/execx.go`, `internal/webui/server.go`, `internal/model/config.go`, `cmd/dellfanctl/main.go` + subcommand files, `Dockerfile`, `deploy/dellfanctl.service.example`, `deploy/dellfanctl.logrotate`, `.github/workflows/release.yml`. HIGH.

---

*Stack research for: Linux IPMI/SMART fan-control daemon with embedded operator web UI (Rust port)*
*Researched: 2026-12-11*
