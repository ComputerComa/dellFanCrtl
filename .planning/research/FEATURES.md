# Feature Research

**Domain:** Embedded operator web UI and network security posture for a headless Linux daemon (Dell PowerEdge fan control via IPMI/SMART) — Rust port of an existing Go daemon
**Researched:** 2026-12-11
**Confidence:** MEDIUM overall (HIGH on crate/API facts verified against crates.io and docs.rs source; MEDIUM on ecosystem practice; LOW on Home Assistant discovery payload abbreviations)

**Scope:** the *target* features only — fail-closed exposure, username/password session auth, TLS with self-signed certificates, CSRF and Origin/Referer validation, preservation of the inventory gate and safety fallback, and the deferred telemetry drop-in layer. Existing Go behavior is documented in `PROJECT.md` and `.planning/codebase/` and is not re-researched here.

---

## Evidence Base: What the Existing UI Actually Is

Facts read directly from the repo that change the shape of these features.

| Fact | Evidence | Consequence |
|---|---|---|
| The UI is pure server-rendered HTML with **zero JavaScript** | `internal/webui/templates/*.html`; the only asset is `static/style.css`; no `<script>`, no `onclick`, no `fetch(`, no `XMLHttpRequest`, no inline `style=` in any of the 7 templates | CSRF protection is the simple form: a synchronizer token in a hidden field. No JS, no CORS, no preflight, no custom-header dance. A strict CSP is achievable with no template changes. |
| Only 4 forms exist, all same-origin `method="post"` | `groups.html`, `inventory.html` (×2), `reporting.html` | Origin/Referer validation is cheap and covers 100% of state changes. There are no GET state changes to clean up. |
| A JSON API exists at `/api/*` (8 routes) and is referenced **only by `server.go` and its own tests** | `internal/webui/server.go:132-138`; grep of templates and static assets for `api/`, `fetch(`, `XMLHttpRequest` returns nothing | `/api/*` is dead surface from the operator's perspective, and it is exactly the programmatic access `PROJECT.md` wants gone. It can be deleted outright rather than merely gated. |
| Auth today is `webui.auth_token`, accepted as a bearer header **or** `?token=`; default bind is `127.0.0.1:9837` | `config.example.yaml:176-180`; `.planning/codebase/INTEGRATIONS.md:51-52` | The config key must be tolerated-and-ignored at cutover, not fatal. See the requirement conflict below. |
| `POST /inventory/approve` gates on a `confirm=yes` form field | `internal/webui/server.go:375` | A deliberate-confirmation guard, not CSRF protection. Keep it; do not count it as one. |
| The `/reporting` page edits `mqtt.*`, `prometheus.*`, `statsd.*`, `zabbix.*` config | `internal/webui/forms.go:148-181`; `reporting.html` | Exporters are deferred in v1, so this page has no function. Needs an explicit decision. |
| The Prometheus exporter defaults to `0.0.0.0:9836` with no auth | `config.example.yaml:144`; `.planning/codebase/CONCERNS.md:57-59` | The one thing that must never be repeated. It also proves a Prometheus sink cannot live on the UI router. |

### Requirement conflict to resolve before planning

`PROJECT.md` requires both "existing `config.yaml` and inventory files load unchanged at cutover" **and** "bearer token / `?token=` dropped outright." These collide on `webui.auth_token`.

1. **Tolerate-and-warn (recommended).** Parse `webui.auth_token` as a known-deprecated key, ignore it, emit a startup warning naming the replacement keys. Every other key loads unchanged. This preserves the compatibility promise exactly, and it is *not* a compatibility path for the auth mechanism — no token is accepted from any header, query parameter, or cookie; the key is inert.
2. **Fail loudly.** Reject any config containing `auth_token`. Honors "no compatibility path for a removed auth mechanism" but breaks the cutover promise for every existing install — and the operator is likely mid-session when they upgrade.

A second, unavoidable consequence: a config with `listen_addr: "0.0.0.0:9837"` and only `auth_token` will now **refuse to start**. That is the intended fail-closed behavior, but it means some existing installs will not come back up after upgrade. This must be a first-class, loudly-logged startup error with the exact remediation — not a generic bind failure.

---

## Table Stakes (Users Expect These)

Features users assume exist. Missing these = product feels incomplete or unsafe.

| Feature | Why Expected | Complexity | Notes |
|---|---|---|---|
| **Loopback default bind (`127.0.0.1`)** | Every comparable embedded admin UI ships this: Syncthing `127.0.0.1:8384`, OpenClaw `gateway.bind=loopback`, openchrome `--http-host 127.0.0.1`. An appliance daemon listening on all interfaces by default is a known anti-pattern. | LOW | Already the Go default (`webui.listen_addr: 127.0.0.1:9837`). Decide explicitly between the literal `127.0.0.1` and `localhost` — see the `Secure`-cookie and Host-header traps. Recommend the literal `127.0.0.1`. |
| **Hard startup refusal on non-loopback without TLS + username + password** | Fail-closed is now standard practice, not a nicety. hzbd/super refuses to start on `0.0.0.0` without a security plugin unless an explicit insecure-bind opt-in is set; openchrome refuses a non-loopback host with no token; OpenClaw documents that a non-loopback bind requires configured auth and that startup fails closed without it. A *warning* is what the Go daemon effectively had, and it is not enough. | LOW | Pure startup validation, no runtime cost. Must evaluate the **resolved** bind address, not the spelling: resolve the hostname once, pin the listener to the result, and re-check the actual listener address before serving. A `localhost` that resolves off-loopback is a real, documented trap. Treat `0.0.0.0`, `::`, and any specific LAN IP as non-loopback. |
| **Explicit, actionable refusal message** | When a daemon refuses to start, the operator is usually mid-upgrade on a headless box with no browser. The error must name the exact keys to set. | LOW | Include the resolved bind address, which of {TLS, username, password} is missing, and the config keys. Log to stderr and the journal. Exit non-zero. Do **not** fall back to binding loopback — silently changing the bind address is worse than failing. |
| **Username/password login with a server-side session cookie** | The stated replacement for bearer tokens, and the ordinary shape for a single-operator admin UI. | MEDIUM | `tower-sessions` 0.15.0 + `axum-login` 0.19.0 (verified: axum-login 0.19 requires `axum ^0.8.1` and `tower-sessions ^0.15.0`). `MemoryStore` is correct here — single process, single operator; losing sessions on restart is acceptable and arguably desirable. |
| **Session cookie hardening** | Table stakes for any cookie-authenticated admin surface. | LOW | `tower-sessions` 0.15 defaults, read from source: `http_only: true`, `same_site: Strict`, `secure: true`, `path: "/"`, `domain: None`, `expiry: None`, cookie name `"id"`. Two required overrides: rename off the generic `"id"` (OWASP session-ID fingerprinting), and **derive `secure` from the actual transport** — see the dependency notes. |
| **Session fixation defense (cycle the session ID on login)** | A pre-authentication session ID that survives login is a classic, cheap-to-fix bug. | LOW | `axum_login::AuthSession::login()` calls `Session::cycle_id()`. Do not bypass it by writing a user id into the session manually. Also cycle on logout and on any privilege change. |
| **Session expiry (inactivity + absolute)** | An admin UI on a shared or headless box must not hold a live session indefinitely. | LOW | `Expiry::OnInactivity` plus an absolute cap enforced in the handler: store a sign-in timestamp in the session and flush when exceeded. Reasonable defaults: 8h inactivity, 12–24h absolute. Both configurable. |
| **Password stored as an Argon2id hash** | Standard practice. `argon2` 0.6.0 + `password-hash` 0.6.1 produce and consume PHC strings. | LOW | Hash verification is CPU-bound — run it under `tokio::task::spawn_blocking` or it will stall the async runtime on a low-core NAS box. |
| **No username enumeration via timing or message** | Cheap, and the login form is the only unauthenticated surface left once the token is gone. | LOW | Verify a precomputed dummy hash when the username is unknown, and return an identical response for unknown-user and wrong-password. |
| **Login rate limiting** | With the token gone, the login form is the brute-force surface. | LOW | `tower_governor` 0.8.0 keyed on peer IP, applied to the login route only — not the whole router, or the readings page will 429 during normal use. Prune limiter state on a timer. On a loopback bind the peer IP is always `127.0.0.1`, so a per-IP limit is effectively global there, which is fine and is the point. |
| **CSRF token on every state-changing request** | OWASP: stateful applications use the synchronizer token pattern. `PROJECT.md` already flags the missing CSRF protection as a known Go defect. | MEDIUM | Because there is no JS and every mutation is an HTML form POST, this is the *simple* form: generate a random ≥128-bit token, store it in the session, render it as a hidden input in the 4 forms, compare in constant time. No extra cookie, no double-submit, no custom headers. Rotate on login and logout. |
| **Origin/Referer validation on state-changing requests** | Explicitly required; OWASP treats it as mandatory defense in depth alongside tokens. | LOW | Rules that matter: if `Origin` is present it must **exactly** match the target origin; if absent, fall back to the `Referer` hostname; if neither establishes a trusted source, **reject** — a missing header and `Origin: null` are not evidence of a same-origin request, and the literal `null` must never be allowlisted. No prefix or substring matching (`example.org.attacker.com` must fail). Derive the target origin from `Host` (correct here — no proxy in the default deployment), with an optional explicit `webui.expected_origin` override for reverse-proxy setups. |
| **`Sec-Fetch-Site` check** | The cheapest reliable cross-site signal; supported in all major browsers since March 2023. | LOW | Reject `cross-site` on any non-safe method. Treat `Sec-Fetch-*` as primary-but-advisory and keep Origin/Referer as the mandatory fallback, which OWASP requires for legacy browsers. |
| **`Host` header validation (DNS rebinding defense)** | **Loopback is not a security boundary.** A page the operator visits can reach `127.0.0.1` via DNS rebinding, and the rebound request carries the attacker's hostname in `Host`. Syncthing has shipped this check on loopback binds since 0.14.6; qwen-serve maintains a Host allowlist for the same reason. | LOW | On a loopback bind, accept only `localhost`, `127.0.0.1`, `[::1]` (plus the bound address and port). On a non-loopback bind, accept the configured names and IPs. Reject everything else with 421/400. This is the single most important control for a loopback-bound privileged UI and the easiest to forget. |
| **`SameSite=Strict` session cookie** | Free CSRF defense in depth; `tower-sessions` already defaults to it. | LOW | Cost: arriving from an external link or bookmark shows a logged-out first load. Acceptable for an admin UI; `Lax` also blocks cross-site POSTs if operators object. Defense in depth, not a token substitute. |
| **TLS with an operator-supplied certificate** | Required by the fail-closed rule; operators with a real cert or a private CA must be able to use it. | LOW | `axum-server` 0.9.2 with the `tls-rustls` feature (`rustls` 0.23.49, `tokio-rustls` 0.26.6): `RustlsConfig::from_pem_file` / `from_pem`. **rustls 0.23 requires installing a crypto provider explicitly** (`rustls::crypto::ring::default_provider().install_default()`) or the process aborts on the first handshake — a startup failure that looks like a cert bug. Validate the key/cert pair at startup and refuse to start on mismatch. |
| **TLS with an auto-generated self-signed certificate** | Home and lab hosts have no CA-issued cert, and the fail-closed rule would otherwise make the UI unusable off-loopback. | MEDIUM | `rcgen` 0.14.12. **Trap, verified from rcgen source:** `CertificateParams::default()` sets `not_before = 1975-01-01` and `not_after = 4096-01-01`. A naively generated cert has a ~2000-year validity, no renewal story, and will trip any policy check on absurd validity. Set `not_before`/`not_after` explicitly (recommend ~397 days to match CA/B Forum norms, or 2 years) and implement renewal. |
| **SANs on the generated certificate** | Chrome 58+ and Firefox 101+ ignore the Common Name entirely; a CN-only cert fails with `NET::ERR_CERT_COMMON_NAME_INVALID` no matter what CN says. | LOW | Include **every** name the operator may type: `localhost`, `127.0.0.1`, `::1`, hostname, FQDN, and every non-loopback IP on the host. `rcgen::CertificateParams::new()` auto-detects IP vs DNS SANs. Without this the operator gets a *name-mismatch* error that looks like a broken cert and cannot be bypassed the same way as an untrusted-issuer error. Allow extra SANs via config. |
| **Persist the generated cert and key to disk** | Regenerating on every restart invalidates every browser exception the operator accepted, so they re-click a security warning on every daemon restart. | LOW | Write to a stable path (e.g. `/var/lib/dellfanctl/tls/`), key `0600`, cert `0644`. The daemon runs as root for `/dev/ipmi0`, so ownership and permissions need explicit handling. Log the SHA-256 fingerprint and expiry at startup so operators can pin or inspect it. |
| **No `?token=` and no bearer token — removed outright** | `PROJECT.md` decision. Query-string tokens leak into browser history, proxy logs, access logs, and `Referer`. | LOW | Delete the code path entirely. Do not accept a token from any header, query parameter, or cookie for backward compatibility. Combined with tolerate-and-warn config handling, existing installs keep booting while no token is ever honored. |
| **HTTP API unreachable without an authenticated session** | `PROJECT.md`: the API is UI-only by design; no API keys, no scripting surface. | LOW | Achieved structurally rather than by policy — see the `/api/*` deletion recommendation in Differentiators. Every route except the login page and the static stylesheet sits behind the session layer. |
| **No CORS headers, ever** | The cheapest structural guarantee that a cross-origin page cannot read the UI's responses. | LOW | Never emit `Access-Control-Allow-Origin`, `-Credentials`, or `-Headers` on any route. This is a "never add" rule, not a feature — assert it in a test. |
| **Clickjacking protection** | An admin UI with an "Approve inventory" button is a clickjacking target. | LOW | `X-Frame-Options: DENY` plus CSP `frame-ancestors 'none'`. |
| **Strict Content-Security-Policy** | OWASP states plainly that XSS defeats all CSRF mitigations, so the CSRF token is only as good as the XSS story. | LOW | **Achievable with zero template changes** — verified: no `<script>`, no inline event handlers, no inline `style=` attributes, and no external resource references in any of the 7 templates. `default-src 'self'; style-src 'self'; script-src 'none'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'` should work as-is. |
| **`Referrer-Policy: no-referrer`** | The `?token=` removal was motivated by referrer leakage; do not reintroduce leakage of UI paths and ids. | LOW | One header. |
| **`X-Content-Type-Options: nosniff`** | Trivial, and the UI serves a stylesheet from the same origin. | LOW | Via `tower-http` 0.7.1 `SetResponseHeaderLayer`. |
| **Request body size limit** | `.planning/codebase/CONCERNS.md` lists oversized bodies as untested in the Go UI. | LOW | axum's `DefaultBodyLimit`, set well below the default for form posts. |
| **Inventory gate and safety fallback preserved exactly** | `PROJECT.md` Core Value: the daemon never takes over the fans on trust. This is the one property that must survive the port unchanged. | HIGH (already exists) | Not a new feature — a **non-regression requirement**. The security rework must not touch it. `POST /inventory/approve` is the *only* route that can move the gate, which makes it the highest-value CSRF target in the app. Treat "approve inventory" and "save groups/curves" as the two routes needing the strongest CSRF, Origin, and confirmation treatment, and write a test asserting a forged cross-origin POST to each is rejected. |
| **Exporter config blocks parse with a startup warning** | Explicit `PROJECT.md` requirement; keeps existing `config.yaml` files working without pretending the exporters exist. | LOW | Parse the `mqtt`, `zabbix`, `prometheus`, `statsd` blocks into typed structs (so typos in *known* keys still surface), then warn once per block that the sink is unavailable in this build. Do not fail on unknown top-level blocks in general — that would break forward compatibility. |
| **Clean shutdown returns the iDRAC to automatic** | Existing validated behavior. A security rework that restarts the daemon more often (cert reload, session-store reset) increases how often this path runs. | LOW (exists) | Worth an explicit test, since the fail-closed rule means more restart attempts in the field. |

---

## Differentiators (Competitive Advantage)

Features that set the product apart. Not required, but valuable — and in several cases *cheaper* than the conventional approach.

| Feature | Value Proposition | Complexity | Notes |
|---|---|---|---|
| **Delete `/api/*` entirely instead of gating it** | Turns "the API is UI-only by design" from a policy into a structural fact. Removes 8 routes, their JSON handlers, and their tests — and with them the whole class of JSON-endpoint CSRF, CORS, and content-type-confusion risk. The UI needs none of it: verified that no template references `/api/`, `fetch(`, or `XMLHttpRequest`. | LOW (net deletion) | **The strongest available answer to the "no programmatic access" requirement, and cheaper than gating.** Caveat: it forecloses live-updating readings without a page reload. If live readings are wanted later, add a single SSE endpoint behind the session layer — do not resurrect a general JSON API. Confirm with the operator first, since `/api/*` may be used by someone's local script today even though this project's UI never calls it. |
| **`dellfanctl set-password` CLI verb writing an Argon2id PHC hash** | Removes the plaintext-password-in-YAML problem without forcing operators to hand-generate a PHC string. Mirrors the existing `inventory approve` CLI pattern, so it fits the tool's shape. | LOW | Additive verb (existing verbs must keep matching the Go daemon). Store the hash under `webui.password_hash`. Keep accepting `webui.password` plaintext for parity with the existing secret-in-YAML model — `webui.auth_token` and `mqtt.password` are plaintext today — but warn when the config file is group- or world-readable. |
| **Auto-generated cert covering every address the host actually has, with a documented fingerprint** | Most self-signed setups fail on the *second* visit because the operator typed a LAN IP that is not in the SAN list. Enumerating interfaces at generation time removes the most common "this certificate is for a different site" confusion. | MEDIUM | Combine with regeneration-on-SAN-change: a DHCP lease change silently invalidates a persisted cert. Log the fingerprint so operators can verify they are talking to their own box. |
| **`webui.expected_origin` plus a documented reverse-proxy posture** | TrueNAS and NAS operators routinely front apps with nginx or Traefik. OWASP is explicit that a `Host`-derived target origin breaks behind a proxy, and that `X-Forwarded-Host` is only trustworthy from proxies that strip client-supplied values. | LOW | Ship an explicit override rather than trusting forwarded headers. Document the supported topologies; refuse to guess. |
| **A startup posture line in `dellfanctl status`** | Makes the fail-closed state *observable*: bind address, TLS on/off, cert fingerprint and expiry, auth configured, and whether the inventory gate is currently open. An operator debugging a refusal at 2am on a headless box needs exactly this. | LOW | Cheap, and it directly reduces the support cost of the fail-closed rule. |
| **Startup validation that reports all posture problems at once** | If the TLS key does not match the cert *and* the password is missing, the operator should learn both in one run — not fix one, restart, and hit the next. | LOW | Aggregate validation errors instead of short-circuiting on the first. |
| **A documented "loopback + Tailscale Serve / reverse proxy" path** | Gives operators who do not want a self-signed warning a supported alternative that keeps the daemon on loopback. Several comparators recommend exactly this trade (OpenClaw prefers Tailscale Serve over LAN binds). | LOW (docs) | No code. Materially improves the experience of the security posture without weakening it. |
| **Telemetry sink interface designed now, with listener ownership solved** | See the deferred-telemetry section below. The interface shape is the expensive decision; the sinks are not. Getting it wrong means Prometheus can never return without violating the UI-only rule. | MEDIUM (design), deferred (impl) | The one design item worth doing in v1 even though no sink ships. |
| **Security regression tests as first-class artifacts** | For a root-privileged daemon whose Core Value is a safety gate, tests asserting "a forged cross-origin POST to `/inventory/approve` is rejected" and "a non-loopback bind without TLS + auth refuses to start" are worth more than most feature work. | LOW | axum routers are testable with `tower::ServiceExt::oneshot` — no port, no browser. This is the cheapest way to make the new posture durable rather than aspirational. |

---

## Anti-Features (Commonly Requested, Often Problematic)

| Anti-Feature | Why Requested | Why Problematic | Alternative |
|---|---|---|---|
| **A second plaintext HTTP listener that redirects to HTTPS** | axum's own TLS examples ship an HTTP→HTTPS redirect server; it feels like a usability win. | It re-opens exactly the exposure the fail-closed rule closes: a plaintext listener on a non-loopback interface, reachable before the redirect, and a downgrade target. It also complicates `Secure` cookie semantics on the first hop. | One listener. If the operator types `http://`, they get a connection error and fix the URL. Document it. |
| **Emitting `Strict-Transport-Security` on the self-signed endpoint** | It is on every security-header checklist. | RFC 6797 requires browsers to end the connection with no user recourse on any certificate error. With a self-signed cert, HSTS removes the click-through and can lock the operator out of their own box with no recovery from the browser. | No HSTS. Never `includeSubDomains` on a host that may share a name with other services. |
| **Trusting `X-Forwarded-Host` / `X-Forwarded-Proto` whenever present** | Makes reverse-proxy setups "just work." | A target origin derived from proxy headers is only trustworthy when the proxy is known *and* strips client-supplied forwarded headers. "Present" is not "trusted." | Explicit `webui.expected_origin`, plus documentation of the supported proxy topology. |
| **Accepting `Origin: null`, or a missing `Origin`/`Referer`, on state-changing requests** | Avoids false rejections from privacy extensions, proxies, and referrer-stripping middleboxes. | `Origin: null` is trivially produced by a sandboxed iframe or a `data:` URL — an attacker can create that context. OWASP and the OWASP WSTG both call this out as a bypass. | Reject. If a legitimate deployment loses the headers, the operator sets `webui.expected_origin` and the token check still applies. |
| **Prefix or substring matching on `Origin`/`Referer`** | Looks equivalent to exact matching and tolerates trailing slashes and default ports. | `example.org.attacker.com` passes a naive prefix or substring check. OWASP calls this out explicitly. | Exact origin comparison (scheme + host + port), normalizing only the documented default-port cases. |
| **A bearer-token fallback "for one release" or a deprecation window** | Softens the migration. | `PROJECT.md`'s decision is explicit and well-reasoned: no compatibility path for an auth mechanism being removed for security reasons. A deprecation window keeps the leakiest path live on a root-privileged fan-control daemon. | Hard removal, tolerate-and-warn on the config key, loud release notes. |
| **API keys, personal access tokens, or a documented scripting surface** | Operators with existing scripts will ask; it feels like a reasonable power-user feature. | Directly contradicts the stated design: the UI is the only client. It also recreates the bearer-token problem in a more permanent form — long-lived secrets in shell history and CI. | No. The CLI already covers automation (`status`, `set-speed`, `revert`) and runs locally with root. |
| **Multi-user accounts, roles, or per-user permissions** | "Real" auth systems have them. | This is a single-operator appliance daemon. Multiple accounts multiply credential-storage, password-reset, and session-management surface for zero benefit, and there is no password-reset path that is not "edit the config as root." | One username, one password. If a second operator needs access, they share the box. |
| **Default credentials (`admin`/`admin`) with a forced change on first login** | Grafana and many appliances do exactly this. | On a headless box the first login may never happen — and a daemon that refuses to start without credentials cannot ship defaults at all. The fail-closed rule and default credentials are mutually exclusive. | No credentials configured by default; the daemon binds loopback with no auth. Setting a password is an explicit operator action. |
| **OAuth/OIDC, SSO, or "Sign in with X"** | Modern and familiar. | Requires an identity provider, outbound network access from an appliance daemon, redirect URIs, and a browser round-trip to a third party — for a UI that is often on a LAN with no internet. | Username/password. |
| **Passkeys / WebAuthn** | Genuinely better phishing resistance, and it works on `http://localhost` because loopback is a secure context. | Meaningful added complexity (registration ceremony, credential storage, recovery) for a single-operator LAN UI whose threat model is "someone on my network," not phishing. | Defer. If ever added, make it an *additional* factor — losing the passkey must not brick access. |
| **ACME / Let's Encrypt automation** | Real certs remove the browser warning entirely. | Requires a public DNS name, outbound internet, a DNS-01 provider credential, and renewal machinery — on a headless LAN appliance. It also means shipping a credential that can mint certificates. | Operator-supplied cert (a private CA or a real cert) is the supported path to a warning-free experience. |
| **A runtime plugin system for telemetry sinks (dlopen, WASM, dynamic libraries)** | It is what the word "plugin" suggests. | Rust has no stable ABI, and the surveyed plugin designs explicitly rule dynamic loading out. For a **root-privileged** daemon that controls fans, loading third-party code at runtime is an unacceptable risk, and it breaks the single-static-`linux/amd64`-binary constraint. | Compile-time and config-time drop-ins: a trait, a factory, and a registry built from config. See below. |
| **`inventory`-style self-registering sinks in v1** | Zero boilerplate; "add a file and it appears." | The linker drops crates nothing references, so the binary must still list every sink as a dependency — the magic is partial. Registration order is unspecified. And it makes feature-gated or `--no-default-features` builds implicit, which matters when each sink drags in a client library. | Explicit registry built from config. Revisit `linkme`/`inventory` only if third-party sinks become a goal — which they cannot, in a single static binary. |
| **A telemetry sink that can block, retry, or backpressure the control loop** | "Don't lose metrics" feels correct. | The Core Value is that fan control never depends on anything untrusted. A slow MQTT broker must never delay a fan decision or a safety fallback. | Bounded channel plus a dedicated task; drop samples on backpressure and count the drops as a metric. Sink failure is logged, never fatal. |
| **A `/reporting` settings form that writes exporter config in v1** | It exists today, and removing UI feels like a regression. | The exporters do not exist in v1. A form that writes `mqtt.*`/`prometheus.*` config which the daemon then ignores with a warning is actively misleading — the operator believes they configured telemetry. | Hide the nav entry, or render `/reporting` read-only with an explicit "telemetry exporters are not available in this build" notice. Do not ship a write path for config that has no effect. |
| **Auto-generating a new certificate on every start** | Simplest implementation; no state to manage. | Invalidates every browser exception the operator accepted, on every restart. For a daemon that restarts on config reload, this means re-clicking a security warning constantly — which trains people to click through warnings everywhere. | Persist cert and key; regenerate only on explicit request, on SAN-set change, or when approaching expiry. |
| **Serving the Prometheus `/metrics` endpoint on the UI router** | One listener, one port, less config. | Prometheus is pull-based and needs a scrape endpoint reachable without a session cookie. Putting it behind the session gate makes it unscrapeable; putting it on the router *outside* the session gate violates the UI-only rule and repeats the Go `0.0.0.0:9836` failure. | A sink that owns its own listener, with its own bind default (loopback) and its own auth story. This is why the sink interface must allow listener ownership. |
| **Treating `127.0.0.1` as a security boundary** | It is the default and it feels safe. | DNS rebinding reaches loopback from any page the operator visits; any local user or process can connect; and a `localhost` that resolves off-loopback silently widens the bind. | Loopback default **plus** Host-header validation, plus authentication whenever the UI is reachable by anything other than the operator's own browser session. |
| **Changing fan-control behavior while reworking the network posture** | The security work touches the same binary; "while we're in there" is tempting. | `PROJECT.md`: this port changes language and network posture, not fan-control behavior. Mixing the two makes the non-regression requirement untestable. | Keep the inventory gate, EMA smoothing, ramp limits, and safety fallback behaviorally equivalent, and prove it separately from the web work. |

---

## Expected Behavior Reference

What "working correctly" means for each area, stated as testable behavior. Requirements should be written from this section.

### Fail-closed exposure
- **Default:** binds `127.0.0.1` on the configured port, no TLS, and no auth required *to start*. The UI is reachable without a password on loopback. This is deliberate and matches Syncthing, OpenClaw, and openchrome. Do not "helpfully" require a password on loopback — that breaks the out-of-the-box experience for the majority of operators who never expose it.
- Non-loopback bind with all three of {TLS configured, username set, password set} → starts and serves TLS.
- Non-loopback bind with any one missing → **exit non-zero before binding**; log the resolved address and exactly which requirement is unmet. No listener is opened. No partial start.
- `0.0.0.0`, `::`, `[::]`, a specific LAN IP, and a hostname resolving off-loopback are all non-loopback. A hostname resolving to loopback is loopback.
- The check runs against the address actually bound, not the configured spelling.
- The rule is evaluated on every start, including after a config reload.

### Session authentication
- Unauthenticated request to any page other than the login page and `/static/style.css` → redirect to login (or 401 for a non-HTML request).
- Correct credentials → new session, **session ID cycled**, cookie set with `HttpOnly`, `SameSite=Strict`, `Path=/`, no `Domain`, and `Secure` **iff** the daemon is serving TLS.
- Wrong password and unknown username → identical response and identical timing profile (dummy-hash verify).
- Logout → server-side session record deleted **and** cookie cleared, session ID cycled.
- Sessions do **not** survive a daemon restart (`MemoryStore` is in-process). Acceptable; document it.
- Password change → all existing sessions invalidated (tie `session_auth_hash` to the password hash, as axum-login does).
- Repeated failed logins from one peer → 429.

### TLS
- Operator-supplied cert/key: loaded at startup, validated (key matches cert, parseable PEM), refuse to start on failure. **No fallback to self-signed** — a configured cert that fails to load is an error, not a hint.
- Auto-generated: created on first start with TLS enabled and no cert configured, persisted with restrictive permissions, reused on subsequent starts.
- Generated cert SANs cover `localhost`, `127.0.0.1`, `::1`, hostname, FQDN, and every non-loopback interface address, plus any operator-configured extras.
- Generated cert validity is explicit and bounded (not rcgen's 1975–4096 default); renewal happens before expiry and is logged.
- Fingerprint and expiry are logged at startup.
- Browser shows an untrusted-issuer interstitial on first visit — expected; the operator accepts it or installs the cert. No HSTS is emitted, so the click-through remains available.
- No HTTP listener exists alongside the TLS listener.

### CSRF and Origin
- Every non-safe method (`POST`, `PUT`, `PATCH`, `DELETE`) requires a valid session CSRF token matching the session's stored token, compared in constant time. Missing, malformed, or mismatched → 403.
- Additionally: `Sec-Fetch-Site: cross-site` → 403. `Origin` present and not an exact match for the target origin → 403. `Origin` absent and `Referer` absent or untrusted → 403. `Origin: null` → 403.
- Safe methods never mutate state.
- The token is rotated on login and logout.
- `POST /inventory/approve` additionally still requires the `confirm=yes` field (existing deliberate-confirmation guard, preserved).
- No response ever carries a CORS header.

### Deferred telemetry ("configurable drop-ins")
- **v1:** `mqtt`, `zabbix`, `prometheus`, `statsd` blocks parse, validate their known keys, and produce one startup warning per block stating the sink is unavailable in this build. The daemon starts normally.
- The sink interface must support **both** push sinks (MQTT, Zabbix, StatsD) and a sink that owns a **listener** (Prometheus). A sample-callback-only trait cannot express Prometheus, and retrofitting listener ownership later means changing every sink.
- Sinks must be non-blocking and failure-isolated from the control loop.
- Each sink owns its own typed config struct and a factory that validates it; the daemon never has a `match` on sink names inside the control loop.
- Adding a sink = add a module, register it in the registry, add its config block. No change to the control loop, the safety fallback, or the web UI.

**Recommended shape** (design input, not a verified fact — see confidence notes):

```rust
// The seam is a trait object, not a discovery backend.
#[async_trait]
pub trait TelemetrySink: Send + Sync + 'static {
    fn name(&self) -> &'static str;
    /// Push sinks return Ok(None); listener-owning sinks (Prometheus) bind here.
    async fn start(&self, ctx: SinkContext) -> Result<Option<ListenerHandle>, SinkError>;
    /// Non-blocking: called from a dedicated task, never from the control loop.
    fn on_sample(&self, sample: &Sample);
    async fn shutdown(&self);
}

pub trait SinkFactory: Send + Sync + 'static {
    fn name(&self) -> &'static str;
    /// Each sink deserializes and validates its own config block.
    fn build(&self, cfg: &serde_yaml_like::Value) -> Result<Box<dyn TelemetrySink>, SinkError>;
}
```

Explicit registration in the binary keeps the dependency graph and the feature flags visible:

```rust
let registry = SinkRegistry::new()
    .register(MqttFactory)        // feature = "sink-mqtt"
    .register(PrometheusFactory)  // feature = "sink-prometheus"
    .register(ZabbixFactory)
    .register(StatsDFactory);
```

Samples reach sinks over a **bounded** channel drained by a dedicated task; on backpressure, drop and increment a `telemetry_dropped_total` counter. The control loop only ever does a non-blocking `try_send`.

---

## Feature Dependencies

```
[Loopback default bind]
    └──requires──> [Bind-address resolution + loopback classification]
                       └──requires──> [Fail-closed startup validation]

[Fail-closed startup validation]
    ├──requires──> [TLS: operator-supplied cert]
    ├──requires──> [TLS: auto-generated self-signed cert]
    │                  └──requires──> [SAN enumeration + persistence + renewal]
    └──requires──> [Username/password config surface]

[Username/password config surface]
    └──requires──> [Session-cookie auth]
                       ├──requires──> [Session store (in-memory)]
                       ├──requires──> [Password hashing (Argon2id)]
                       ├──requires──> [Session ID cycling]
                       ├──requires──> [Session expiry]
                       └──requires──> [Login rate limiting]

[Session-cookie auth]
    ├──requires──> [CSRF synchronizer token]
    │                  └──requires──> [Session store (in-memory)]   (token lives in the session)
    ├──requires──> [Origin/Referer validation]
    │                  └──requires──> [Host header validation]      (target-origin derivation)
    ├──requires──> [Cookie attribute hardening]
    │                  └──requires──> [Transport-aware Secure flag]  (depends on TLS on/off)
    └──enables───> [Deletion of /api/*]

[Strict CSP]             ──enhances──> [CSRF synchronizer token]
[Host header validation] ──enhances──> [Loopback default bind]
[Login rate limiting]    ──enhances──> [Session-cookie auth]
[Session-cookie auth]    ──enhances──> [Inventory gate]   (only authenticated operators can approve)

[Telemetry sink interface]
    └──requires──> [Deferred: config-block parse-and-warn]
    └──conflicts──> [UI-only HTTP API]   (a Prometheus sink needs its own listener, not a UI route)

[Fail-closed startup validation]   ──conflicts──> [Default credentials]
[Bearer-token compatibility window] ──conflicts──> [Bearer token removed outright]
[HSTS on a self-signed endpoint]    ──conflicts──> [Auto-generated self-signed cert]
[Second plaintext redirect listener] ──conflicts──> [Fail-closed startup validation]
```

### Dependency Notes

- **CSRF synchronizer token requires the session store.** The token lives in the session, so CSRF cannot be implemented before session auth. Conversely, session auth without CSRF is not shippable. They are one phase, not two.
- **Origin validation requires Host-header validation.** The target origin is derived from `Host` (no proxy by default). If `Host` is attacker-controlled — precisely the DNS-rebinding case — the Origin check compares attacker-origin to attacker-origin and passes. Host validation must land first or in the same change.
- **Cookie `Secure` depends on the TLS decision.** `tower-sessions` defaults `secure: true`. On a plain-HTTP loopback bind, MDN states that an insecure origin cannot set a `Secure` cookie and that the `https:` requirement is ignored for localhost; the W3C Secure Contexts spec treats `127.0.0.0/8` and `::1` as potentially trustworthy, so Chrome and Firefox accept `Secure` cookies on `http://127.0.0.1`. But Safari has historically not accepted `Secure` cookies from `http://localhost`, and tooling behavior diverges between `localhost` and `127.0.0.1`. Deriving `Secure` from the actual transport avoids a silent "login does nothing" bug. Decide this when TLS lands, not before.
- **`__Host-` cookie prefix requires TLS.** It requires `Secure` + `Path=/` + no `Domain`, set from a secure origin. Use it only when TLS is on; use a plain app-specific name otherwise.
- **Deleting `/api/*` is enabled by session auth.** Once every page is session-gated and the UI needs no JSON, the routes are pure attack surface.
- **Strict CSP enhances the CSRF token.** OWASP states that XSS defeats all CSRF mitigations, so the token's value is conditional on there being no XSS. This codebase can achieve a very strict CSP with no template changes — the CSP is not cosmetic, it is what makes the token meaningful.
- **Session auth enhances the inventory gate.** `POST /inventory/approve` is the only route that can move the hardware-approval gate. Authentication, CSRF, and the existing `confirm=yes` field are three independent guards on the single most safety-relevant action in the app.
- **Telemetry sink interface conflicts with the UI-only API.** Prometheus is pull-based and needs an endpoint a scraper can reach without a session cookie. It cannot live on the UI router. This must be resolved in the *interface design*, not at Prometheus-implementation time.
- **Fail-closed startup validation conflicts with default credentials.** A daemon that refuses to start without credentials cannot ship defaults. That is a feature, not a limitation.
- **HSTS conflicts with self-signed certs** — there is no "HSTS but allow bypass" setting.

---

## MVP Definition

### Launch With (v1)

Everything below is required for the port to be a safe replacement for the Go daemon. None of it is optional.

- [ ] **Loopback default bind** — matches the Go default; safe out of the box.
- [ ] **Bind-address resolution + loopback classification** — prerequisite for the fail-closed rule and for Host validation.
- [ ] **Fail-closed startup validation** (non-loopback requires TLS + username + password, else exit non-zero with an actionable message) — the headline security requirement.
- [ ] **TLS with an operator-supplied cert** — `axum-server` + rustls, explicit crypto-provider install, startup validation of the key/cert pair.
- [ ] **TLS with an auto-generated self-signed cert** — explicit validity window, full SAN set, persisted with a `0600` key, fingerprint and expiry logged, renewal before expiry.
- [ ] **Username/password session auth** — `tower-sessions` + `axum-login`, `MemoryStore`, Argon2id, session-ID cycling, inactivity + absolute expiry, no username enumeration.
- [ ] **Transport-aware cookie attributes** — `HttpOnly`, `SameSite=Strict`, `Path=/`, no `Domain`, `Secure` iff TLS.
- [ ] **CSRF synchronizer token in all 4 forms** — constant-time compare, rotated on login and logout.
- [ ] **Origin/Referer + `Sec-Fetch-Site` validation on all state-changing requests** — exact match, reject missing and `null`.
- [ ] **Host-header validation** — DNS-rebinding defense; required for the Origin check to mean anything.
- [ ] **Login rate limiting** on the login route only.
- [ ] **Security headers** — strict CSP, `X-Frame-Options: DENY`, `frame-ancestors 'none'`, `Referrer-Policy: no-referrer`, `X-Content-Type-Options: nosniff`, body-size limit.
- [ ] **No CORS headers on any route**, asserted by a test.
- [ ] **Bearer token and `?token=` removed outright**; `webui.auth_token` parsed as deprecated-and-ignored with a startup warning.
- [ ] **Exporter config blocks parse and warn** rather than failing.
- [ ] **Inventory gate and safety fallback preserved exactly**, with a non-regression test.
- [ ] **Security regression tests** — forged cross-origin POST to `/inventory/approve` and `/groups` rejected; non-loopback without TLS + auth refuses to start; unauthenticated request to a protected page redirects.
- [ ] **Telemetry sink interface defined** (trait + factory + registry + listener ownership), even with zero sinks implemented — the design is the expensive part, and it is constrained by the UI-only API rule.

### Add After Validation (v1.x)

- [ ] **`/api/*` deletion** — verify with the operator that no local script depends on it, then delete. Cheap, but it needs a confirmation step, so it does not belong on the port's critical path.
- [ ] **`dellfanctl set-password`** CLI verb writing an Argon2id PHC hash.
- [ ] **`webui.expected_origin`** override plus reverse-proxy documentation.
- [ ] **Posture reporting in `dellfanctl status`** — bind, TLS, cert fingerprint and expiry, auth configured, gate state.
- [ ] **Aggregated startup validation** — report all posture problems in one run rather than the first.
- [ ] **Tailscale Serve / reverse-proxy deployment guide** — documentation only.

### Future Consideration (v2+)

- [ ] **MQTT sink** — `rumqttc` 0.25.1, verified to cover both MQTT 3.1.1 at the crate root and MQTT 5 in `rumqttc::v5`. Note the workspace is splitting into protocol-specific `rumqttc-v4-next` / `rumqttc-v5-next` packages, so re-check the package name before pinning. Includes Home Assistant discovery: **retained** JSON config on `<discovery_prefix>/<component>/<node_id>/<object_id>/config`, state published **unretained** on the declared state topic, `unique_id` plus a `device` block, and an availability/birth topic.
- [ ] **Prometheus sink** — own listener, loopback default, never `0.0.0.0`; `prometheus-client` 0.26.0 with an app-owned `Registry` to avoid the global-registry trap.
- [ ] **Zabbix sink** — sender/trapper protocol to TCP 10051; trapper items must pre-exist server-side with `Allowed hosts` set. Fire-and-forget push.
- [ ] **StatsD sink** — UDP, `bucket:value|type` lines with `c`/`g`/`ms`/`h`/`s`, optional `|@sample_rate` and DogStatsD `|#tag:value`; multiple metrics per packet.
- [ ] **Sink hot-reload / reconcile** — only if config reload becomes a requirement; id-keyed reconcile, as in the `chorda` loader design.
- [ ] **Passkeys as an additional factor** — only if the threat model shifts from "someone on my LAN" to phishing.

### Defer explicitly

- **All five telemetry sinks.** They exist and work in the Go daemon; v1 is a port, and the sink interface is the only part worth designing now.
- **The `/reporting` write path.** Do not ship a form that writes config the daemon ignores. Hide the nav entry or render the page read-only with an explicit notice.

---

## Feature Prioritization Matrix

| Feature | User Value | Implementation Cost | Priority |
|---|---|---|---|
| Loopback default bind | HIGH | LOW | P1 |
| Bind resolution + loopback classification | HIGH | LOW | P1 |
| Fail-closed startup validation + actionable error | HIGH | LOW | P1 |
| Username/password session auth | HIGH | MEDIUM | P1 |
| Argon2id password hashing | HIGH | LOW | P1 |
| Session ID cycling + expiry | MEDIUM | LOW | P1 |
| Transport-aware cookie attributes | HIGH | LOW | P1 |
| CSRF synchronizer token | HIGH | MEDIUM | P1 |
| Origin/Referer + `Sec-Fetch-Site` validation | HIGH | LOW | P1 |
| Host-header validation (DNS rebinding) | HIGH | LOW | P1 |
| TLS with operator-supplied cert | HIGH | LOW | P1 |
| TLS with auto-generated self-signed cert (SANs, persistence, renewal) | HIGH | MEDIUM | P1 |
| Bearer token + `?token=` removal; config tolerate-and-warn | HIGH | LOW | P1 |
| Exporter config blocks parse-and-warn | MEDIUM | LOW | P1 |
| Inventory gate + safety fallback non-regression | HIGH | MEDIUM (verification) | P1 |
| Security regression tests | HIGH | LOW | P1 |
| Strict CSP + frame-ancestors + nosniff + referrer policy | MEDIUM | LOW | P1 |
| No-CORS invariant + test | MEDIUM | LOW | P1 |
| Login rate limiting | MEDIUM | LOW | P1 |
| Telemetry sink interface (design only) | MEDIUM | MEDIUM | P1 |
| Body-size limit | LOW | LOW | P1 |
| `/api/*` deletion | MEDIUM | LOW | P2 |
| `set-password` CLI verb | MEDIUM | LOW | P2 |
| `webui.expected_origin` + proxy docs | LOW | LOW | P2 |
| Posture in `dellfanctl status` | MEDIUM | LOW | P2 |
| Aggregated startup validation errors | LOW | LOW | P2 |
| Tailscale Serve deployment guide | LOW | LOW | P2 |
| MQTT + HA discovery sink | MEDIUM | MEDIUM | P3 |
| Prometheus sink (own listener) | MEDIUM | MEDIUM | P3 |
| Zabbix sink | LOW | MEDIUM | P3 |
| StatsD sink | LOW | LOW | P3 |
| Sink hot-reload | LOW | MEDIUM | P3 |
| Passkeys | LOW | HIGH | P3 |

**Priority key:** P1 = must have for launch; P2 = should have, add when possible; P3 = future consideration.

---

## Competitor Feature Analysis

| Feature | Syncthing (GUI) | OpenClaw Gateway | qwen serve | hzbd/super daemon | openchrome HTTP daemon | **Our approach** |
|---|---|---|---|---|---|---|
| Default bind | `127.0.0.1:8384` | `loopback` (`auto` → `0.0.0.0` in containers) | `127.0.0.1` | `127.0.0.1` | `127.0.0.1` | `127.0.0.1`, literal |
| Non-loopback without auth | Warns; docs advise setting a username, a strong password, and HTTPS | **Fails closed** | Generates an ephemeral bearer and prints it once — never silent | **Refuses to start** unless an explicit insecure-bind opt-in is set | **Refuses to start** | **Refuses to start** — no silent fallback, no ephemeral credential, no opt-out flag |
| Auth mechanism | Username/password for the GUI; API key for REST | Shared token/password, or a trusted proxy | Bearer + device flow | Security plugin | Bearer token | Username/password + session cookie; no API key, no token of any kind |
| TLS | Optional HTTPS on the GUI port | Via trusted proxy | Not primary | Not documented | Not documented | **Required** for any non-loopback bind; operator-supplied or auto-generated self-signed |
| DNS-rebinding defense | **Yes** — Host check on loopback binds since 0.14.6 | Not documented | **Yes** — Host allowlist on loopback | Not documented | Not documented | **Yes** — Host allowlist on loopback; required for Origin validation to be meaningful |
| Origin control | Not documented | Mutable origin allowlist; 403 on mismatch | Origin allowlist + per-route mutation gate | Not documented | Not documented | Exact-match Origin/Referer on state changes, reject missing and `null`, plus `Sec-Fetch-Site` |
| CSRF tokens | Not documented | Not documented | Not documented | Not documented | Not documented | Synchronizer token in the session, hidden form field, constant-time compare |
| Programmatic API | **Yes** — REST API with an API key | Yes | Yes | Yes | Yes | **No** — UI-only by design; `/api/*` deleted rather than gated |
| Session store | In-process | In-process | In-process | In-process | In-process | In-process `MemoryStore`; sessions die with the daemon |
| Telemetry extensibility | n/a | n/a | n/a | n/a | n/a | Trait + factory + config-driven registry; listener-owning sinks allowed; no runtime loading |

**Where we differ deliberately:** every comparator that offers a programmatic API keeps a token or API key alive alongside the UI. This project removes it — the API *is* the UI. That is the sharpest available differentiator and also the largest migration break, so it needs loud release notes.

---

## Confidence Assessment

| Area | Confidence | Basis |
|---|---|---|
| Crate versions and dependency constraints | **HIGH** | Queried the crates.io API directly on 2026-12-11: `axum` 0.8.9, `axum-server` 0.9.2, `axum-login` 0.19.0, `tower-sessions` 0.15.0, `axum-extra` 0.12.6, `rcgen` 0.14.12, `rustls` 0.23.49, `tokio-rustls` 0.26.6, `argon2` 0.6.0, `password-hash` 0.6.1, `tower-governor` 0.8.0, `tower-http` 0.7.1, `rumqttc` 0.25.1, `prometheus-client` 0.26.0, `rust-embed` 8.14.0. axum-login 0.19.0 → `axum ^0.8.1` and `tower-sessions ^0.15.0`, verified from its dependency list. |
| `tower-sessions` 0.15 cookie defaults | **HIGH** | Read `SessionConfig::default()` from the docs.rs source for 0.15.0: `name: "id"`, `http_only: true`, `same_site: Strict`, `expiry: None`, `secure: true`, `path: "/"`, `domain: None`, `always_save: false`. |
| `rcgen` 0.14.12 default validity | **HIGH** | Read `impl Default for CertificateParams` from source: `not_before = 1975-01-01`, `not_after = 4096-01-01`. |
| OWASP CSRF guidance | **HIGH** | OWASP CSRF Prevention Cheat Sheet and OWASP WSTG, fetched 2026-12-11. |
| Cookie `Secure` semantics on loopback | **HIGH** (spec) / **MEDIUM** (per-browser) | MDN `Set-Cookie` (last modified 2026-09-01) plus the W3C Secure Contexts definition of potentially trustworthy origins. Per-browser behavior — Safari on `http://localhost`, and `127.0.0.1` vs `localhost` divergence in tooling — is MEDIUM, sourced from secondary reports including a Playwright issue. **Recommend deriving `Secure` from the transport rather than relying on the localhost exception.** |
| TLS / self-signed / SAN / HSTS behavior | **HIGH** | RFC 6797 (HSTS forbids bypass on a certificate error), Chrome 58 / Firefox 101 CN-ignored behavior, rcgen docs, rustls 0.23 crypto-provider requirement. |
| DNS rebinding + Host validation | **HIGH** | OWASP WSTG DNS Rebinding test case plus multiple independent secondary sources; Syncthing documents the check as a shipped feature. |
| Fail-closed comparators | **MEDIUM** | Project/vendor docs for Syncthing, OpenClaw, qwen-serve, hzbd/super, openchrome. Behavior is documented, not independently tested. |
| Rust plugin-registry patterns | **MEDIUM** | One April-2026 survey (rsconstruct) plus `inventory`/`linkme` official docs and two ADRs. The survey's conclusion that no crate combines link-time registration with per-plugin config and validation is a single source — treat it as a design input, not a proven fact. |
| Recommended sink trait shape | **LOW–MEDIUM** | Synthesized from the surveyed patterns; not validated against an implementation. Design input only. |
| HA MQTT discovery payload details | **LOW–MEDIUM** | Official HA docs confirm topic structure, retain-on-config, and the retain-on-state warning. The abbreviated payload keys (`uniq_id`, `stat_t`, `dev`, `avty_t`) come from a secondary source — verify against HA docs when the MQTT sink is implemented. |
| Zabbix / StatsD wire formats | **MEDIUM** | Official Zabbix trapper docs and Datadog DogStatsD docs. |
| Existing-UI facts used as evidence | **HIGH** | Read directly from the repo: `internal/webui/server.go`, `forms.go`, `templates/*.html`, `static/`, `config.example.yaml`, and `.planning/codebase/`. |

### Gaps to address in phase-specific research

- **`/api/*` usage outside this repo.** The routes are unreferenced by this project's UI, but an operator may have built a script against them. This needs a decision, not more research.
- **`localhost` vs `127.0.0.1` as the default bind.** Affects `Secure`-cookie behavior, the Host allowlist, and operator muscle memory. Pick one and be consistent; recommend the literal `127.0.0.1`.
- **Reverse-proxy topologies in the field.** TrueNAS catalog deployments may sit behind a proxy. The `expected_origin` design depends on what those deployments actually look like — worth asking the operator.
- **Cert validity window.** 397 days (CA/B Forum norm) vs 2 years. Affects renewal frequency and the expired-cert-lockout risk. Low stakes; decide during implementation.
- **`Secure` cookie behavior on Safari over `http://localhost`.** Deriving `Secure` from the transport sidesteps the question, but a small browser-matrix check would confirm it.
- **YAML parser choice** — not a feature, but it gates "existing `config.yaml` loads unchanged." `serde_yaml` was archived at `0.9.34+deprecated` in March 2024; maintained options include `serde_norway`, `serde-saphyr`, `yaml-rust2`, `noyalib`, `yaml_serde`, and `serde_yaml_ng`. **The Norway problem matters here:** YAML 1.1 vs 1.2 boolean coercion (`on`/`off`/`yes`/`no`) can change how an existing config parses. Verify against the real `config.yaml` corpus before choosing.

---

## Sources

**Security guidance (primary)**
- [OWASP CSRF Prevention Cheat Sheet](https://cheatsheetseries.owasp.org/cheatsheets/Cross-Site_Request_Forgery_Prevention_Cheat_Sheet.html) — synchronizer token, signed double-submit, Fetch Metadata, Origin/Referer rules, missing/`null` rejection
- [OWASP WSTG — CSRF](https://wstg.owasp.org/latest/10-Session_Management/05-Cross_Site_Request_Forgery/) — Origin/Referer bypass test cases
- [OWASP WSTG — DNS Rebinding](https://wstg.owasp.org/latest/15-Client-side/19-DNS_Rebinding) — Host-header validation as the primary defense
- [OWASP Session Management Cheat Sheet](https://cheatsheetseries.owasp.org/cheatsheets/Session_Management_Cheat_Sheet.html) — cookie attributes, session-ID naming
- [MDN — Set-Cookie](https://developer.mozilla.org/en-US/docs/Web/HTTP/Reference/Headers/Set-Cookie) (last modified 2026-09-01) — `Secure`/`HttpOnly`/`SameSite`, `__Host-`/`__Secure-`/`__Http-` prefixes, localhost exception
- [RFC 6797 — HTTP Strict Transport Security](https://datatracker.ietf.org/doc/html/rfc6797) and [MDN — Strict-Transport-Security](https://developer.mozilla.org/en-US/docs/Web/HTTP/Reference/Headers/Strict-Transport-Security) — no bypass on a certificate error

**Rust crates (primary — crates.io API and docs.rs source, queried 2026-12-11)**
- [axum-login 0.19.0](https://docs.rs/axum-login/latest/axum_login/) — `AuthUser`/`AuthnBackend`/`AuthzBackend`, `login_required!`, `AuthSession::login` session cycling
- [tower-sessions 0.15.0 source](https://docs.rs/crate/tower-sessions/0.15.0/source/src/service.rs) — `SessionConfig::default()` cookie attributes
- [tower-sessions on crates.io](https://crates.io/crates/tower-sessions) — `MemoryStore`, `Expiry`, signed/private cookie modes
- [axum-server 0.9.2 — `RustlsConfig`](https://docs.rs/axum-server/latest/axum_server/tls_rustls/struct.RustlsConfig.html) and [changelog](https://packagetrack.dev/cargo/axum-server) — `from_pem`/`from_pem_file`/`from_config`, `bind_rustls`, 0.9 TLS-acceptor breaking change
- [rcgen 0.14.12 docs](https://docs.rs/rcgen/latest/rcgen/) and [`certificate.rs` source](https://docs.rs/crate/rcgen/0.14.12/source/src/certificate.rs) — `generate_simple_self_signed`, SAN auto-detection, `signed_by`, default validity 1975→4096
- [axum TLS examples](https://github.com/tokio-rs/axum/blob/main/examples/tls-rustls/src/main.rs) — rustls crypto-provider install requirement
- [rune_axum_csrf](https://docs.rs/rune_axum_csrf/latest/rune_axum_csrf) and [axum-tower-sessions-csrf](https://docs.rs/axum-tower-sessions-csrf) — signed double-submit and session-stored synchronizer-token middleware; [axum_csrf 0.12](https://docs.rs/axum_csrf) and [axum-csrf-sync-pattern](https://lib.rs/crates/axum-csrf-sync-pattern) as older/alternative options
- [tower_governor](https://github.com/benwis/tower-governor) and the [Axum deployment guide](https://www.mintlify.com/tokio-rs/axum/guides/deployment) — rate limiting
- [inventory](https://docs.rs/inventory/latest/inventory/) and [linkme](https://github.com/dtolnay/linkme) — link-time plugin registration
- [rumqttc](https://docs.rs/rumqttc/latest/rumqttc/) and [rumqtt protocol versions](https://deepwiki.com/bytebeamio/rumqtt/4.3-protocol-versions) — MQTT 3.1.1 + MQTT 5; [rumqttc-v4-next](https://docs.rs/rumqttc-v4-next/latest/rumqttc/index.html) workspace split
- [prometheus-client](https://docs.rs/prometheus-client/latest/prometheus_client/) — app-owned `Registry`, text encoding
- [RustSec RUSTSEC-2025-0068](https://rustsec.org/advisories/RUSTSEC-2025-0068.html) and [serde_yaml deprecation status](https://recursiveai.org/oneyaml/articles/serde-yaml-deprecated) — YAML crate status for config compatibility

**Comparators (fail-closed exposure)**
- [Syncthing — The GUI Listen Address](https://docs.syncthing.net/v2.1.0/users/guilisten) and [FAQ](https://docs.syncthing.net/v1.22.0/users/faq.html) — loopback default, password + HTTPS guidance, Host-header check since 0.14.6
- [OpenClaw Gateway — network exposure](https://github.com/openclaw/openclaw/blob/main/docs/gateway/security/network-exposure.md) — `gateway.bind=loopback`, non-loopback requires auth and fails closed
- [qwen serve — Auth & Security Model](https://qwenlm.github.io/qwen-code-docs/en/developers/daemon/12-auth-security/) — boot refusal rules, Host allowlist, Origin allowlist, mutation gate
- [hzbd/super — Security Policies and Boundaries](https://deepwiki.com/hzbd/super/5.3-security-policies-and-boundaries) — fail-closed bind policy with explicit opt-in
- [openchrome — HTTP daemon](https://github.com/shaun0927/openchrome/blob/main/docs/getting-started/http-daemon.md) — loopback default, non-loopback-without-auth startup error

**Plugin architecture**
- [rsconstruct plugin-registry survey](https://docs.rs/crate/rsconstruct/latest/source/docs/src/internal/plugin-registry-survey.md) (April 2026) — no crate combines link-time registration with per-plugin config, defaults/validation, and name-to-factory mapping
- [chorda](https://crates.io/crates/chorda) — plugin kinds vs configured entries, id-keyed reconcile

**Telemetry wire formats**
- [Home Assistant — MQTT Discovery](https://www.home-assistant.io/docs/mqtt/discovery) and [MQTT Sensor](https://www.home-assistant.io/integrations/sensor.mqtt) — retained config, unretained state, `unique_id` and device block
- [Zabbix — trapper items](https://www.zabbix.com/documentation/current/en/manual/config/items/itemtypes/trapper) — sender protocol on TCP 10051, `Allowed hosts`
- [Datadog — DogStatsD datagram format](https://docs.datadoghq.com/developers/dogstatsd/datagram_shell) and [StatsD wire protocol](https://apis.apis.io/apis/statsd/statsd-wire-protocol) — metric types, sample rate, tags

**Certificate trust**
- [mkcert](https://github.com/FiloSottile/mkcert) and [Stack Harbor — Trusted HTTPS on localhost](https://stackharbor.com/en/knowledge-base/mkcert-local-https-development) — per-OS and per-browser trust stores, Firefox NSS, `security.enterprise_roots.enabled`

---
*Feature research for: embedded operator web UI and network security posture for a headless IPMI fan-control daemon (Rust port)*
*Researched: 2026-12-11*
