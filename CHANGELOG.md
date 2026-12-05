# Changelog

## 0.4.2 — 2026-12-05

- **Fixed: unbounded memory growth on the failure path**: a flapping uplink
  (clients retrying against a dead or stalled upstream) grew RSS without
  bound until the host OOMed, while healthy idle instances stayed flat.
  Two defects let every client connection leave resources behind for the
  process lifetime:
  - The SOCKS5 and HTTP proxy shutdown watchers parked on the lane context
    and never exited when their connection finished, leaking one goroutine
    and its retained connection per accepted connection. Watchers now exit
    with the connection they guard.
  - The lane egress wrapper and the hijacked-connection wrapper embed
    `net.Conn`, whose method set lacks `CloseWrite`, so the relay's
    half-close silently degraded to a no-op: a client that FINed never
    signalled the upstream, and tunnels whose peer waits for that FIN
    wedged forever under the default (no) `idle_timeout`, retaining both
    relay goroutines and their buffers. Both wrappers now forward
    `CloseWrite`.
  Health-probe paths were already bounded and fail-closed semantics are
  unchanged. Regression tests cover FIN propagation through both
  protocols and goroutine boundedness under failure-path churn.
- **Fixed: upstream handshakes now honor the caller's deadline**: a
  proxy that completed the TCP connect and then stalled held a health
  probe for the full 15s handshake default while the probe budget was
  5s, stretching probe rounds to three times the configured interval and
  delaying candidate retirement. The context deadline now caps the
  handshake whenever it is sooner, and cancellation without a deadline
  unblocks the pending read; callers imposing no budget keep the 15s
  default. Both the SOCKS5 and HTTP CONNECT handshakes are fixed.
- **Fixed: release notes exclude scoped conventional commits**: the
  changelog filter now matches `docs`/`chore`/`test` with or without a
  scope or `!`, so housekeeping commits no longer leak into release
  bodies.

## 0.4.1 — 2026-10-28

- **Discovery on links without a default route**: a link configured with
  `ipv4.never-default=yes` installs no default route, and NetworkManager then
  reports an empty `IP4.GATEWAY`, so all three gateway sources missed it;
  discovery skipped the link and its lane failed closed although the upstream
  proxy was reachable. `gatewayFor` now falls back to DHCP option 3 (routers)
  read through `nmcli`, which survives that configuration. Links that do
  publish a default route are unaffected — the new source runs last.

## 0.4.0 — 2026-10-22

- **Candidate lanes (automatic failover)**: a lane can hold an ordered set of
  `(interface, upstream)` candidates instead of one fixed NIC. Each client
  connection is pinned to one candidate for resolve+dial+UDP; ordering is
  priority → probe delay → config order. Every candidate is health-probed
  through its own interface (2 consecutive failures = dead, 1 success =
  recovered); with `strict: true` the lane fails closed when none is healthy.
- **Failure taxonomy**: only transport failures (dial errors, timeouts,
  handshake IO, fail-closed refusals) trigger failover. Application-level
  upstream rejections (SOCKS5 reply ≠ 0, HTTP CONNECT non-2xx) are returned to
  the client and never penalise candidate health.
- **Auto-discovery (Linux)**: `discover:` enumerates selected interfaces,
  resolves each interface's *own* gateway (`via` override →
  `/proc/net/route` → systemd-networkd lease → `nmcli`) and TCP-checks the
  configured proxy ports on that gateway only — no subnet scans, no global
  default route, no vendor/MAC assumptions. Discovered candidates rank below
  static ones (100 vs 1000) and vanish when the port stops answering.
- **Maintainable port lists**: global `discovery.ports` (default
  `[10808, 10809, 7890, 7891]`) plus per-lane `discover.ports` overrides,
  deduplicated. Changing the global list on SIGHUP restarts only lanes with a
  `discover:` block.
- **CLI**: `niclane discover` shows the current scan (interface, upstream,
  source, health, delay); `niclane test` and `niclane status` gain
  candidate-aware output; `/status` exposes per-candidate state under
  `candidates`.
- Legacy single-interface lanes are unchanged; combining `interface`/
  `upstream` with `candidates`/`discover` is rejected by validation.

## 0.3.2 — 2026-10-07

- **Agent skill ships with every release**: `skills/niclane/SKILL.md` (the
  operate-loop skill for coding agents) is bundled into all release archives
  alongside the binary and docs, and can be installed with a single curl —
  see the README "Agent skill" section.

## 0.3.1 — 2026-10-07

Full-codebase review (three parallel audit passes + staticcheck); fixes:

- **UDP ASSOCIATE leak (critical)**: closing the TCP control connection never
  tore the association down — the client-facing socket, the lane-bound socket
  and two goroutines leaked per association. Both sockets are now closed on
  association end.
- **Half-close semantics**: relays no longer full-close both connections on
  the first EOF; a clean EOF half-closes the peer so CONNECT tunnels keep
  flowing (a client that FINs after its request still gets the response).
- **Shared idle timeout**: the idle deadline is now a watchdog over a shared
  activity timestamp — one-directional transfers (long downloads) are no
  longer killed, and a wedged peer cannot pin a tunnel forever.
- **UDP hardening**: datagrams from sources other than the current relay
  target are dropped (RFC 1928 replies come from the target); CONNECT
  success replies use a zero BND.ADDR instead of leaking the egress NIC IP.
- **Pipelined bytes after CONNECT** are delivered to the backend instead of
  being dropped (prefix conn over the hijacked buffer).
- **DoH bootstrap loop guard**: an endpoint whose family never matches the
  lane source fails explicitly instead of recursing through itself.
- **Capability-aware binding**: without SO_BINDTODEVICE permission (old
  kernels) lanes degrade to source-IP mode instead of reporting healthy while
  every dial would EPERM; `tcp6`/`udp6` now filter IPv4 answers.
- **Reload all-or-nothing**: the admin listener is pre-flighted before any
  lane is touched — a bad admin address no longer loses the endpoint or
  desyncs `/status`; lanes now cancel in-flight connections on reload/stop;
  `/metrics` prunes removed lanes and types counters correctly.
- **CLI hardening**: `niclane test` no longer panics on an unparseable
  `--url`; SIGHUP is registered before startup so an early signal cannot kill
  the process; `bench` reports honest elapsed time and picks the fastest lane
  only among successful ones.
- Unbound lanes with `dns: system` regain dialer-side resolution (Happy
  Eyeballs across address families).

## 0.3.0 — 2026-10-07

- **DNS-over-HTTPS lanes**: `dns: doh` resolves domains via the DNS-JSON API
  (default endpoints: AliDNS `223.5.5.5`, Cloudflare `1.1.1.1`, both
  IP-literal so no bootstrap resolution is needed) with the HTTPS query
  itself dialed through the lane. Custom endpoints via `doh: [...]`.
- **UDP ASSOCIATE domain targets now resolve through the lane's DNS mode**
  (lane / doh / system) instead of always using the system resolver — no more
  DNS leak through the UDP relay path.
- **Release binaries**: goreleaser-based GitHub Releases (linux/darwin/windows,
  amd64+arm64, checksums) on `v*` tags.
- Verified live: device-pinned lanes resolving through AliDNS DoH and
  egressing their own NIC.

## 0.2.0 — 2026-10-07

- **`niclane bench` / `niclane bench serve`**: per-lane throughput measurement
  and comparison against an echo sink (`-target`, `-duration`, `-block`).
  Verified on real hardware: a device-pinned lane cannot even route into
  another NIC's subnet — isolation you can measure.
- **SIGHUP hot-reload**: `niclane serve` now re-reads the config on SIGHUP.
  Lanes are added, removed and replaced live; unchanged lanes keep running
  with their metrics continuity; an invalid config is rejected and the
  previous state keeps serving. New `internal/supervisor` owns the runtime.
- **Windows**: unprivileged egress pinning via `IP_UNICAST_IF` /
  `IPV6_UNICAST_IF` (transmit-path only, documented best-effort).
- Health metrics are populated synchronously at lane start, so `/status` and
  `niclane status` no longer race the first health-check tick.

## 0.1.0 — 2026-10-07

- Initial release: SOCKS5 (CONNECT + UDP ASSOCIATE) and HTTP proxy lanes with
  device-pinned egress (`SO_BINDTODEVICE` on Linux, `IP_BOUND_IF` on macOS,
  source-IP fallback elsewhere), fail-closed health monitoring, per-lane DNS
  with loopback-NS substitution, upstream chaining, `doctor` / `test` /
  `status` commands, Prometheus `/metrics`, bilingual README, three-platform
  CI with `-race`.
