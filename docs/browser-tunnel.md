# Browser tunnel unit: loopback-only remote sign-in tunnel

[Documentation home](README.md) · [Network, remote access, and files](08-network-remote-access-and-files.md)

The `browser-tunnel` unit package (`internal/units/browsertunnel/`, `EPC-006`,
`SPC-002`, user scope) ships the Go protocol primitives, interfaces, handle
store, client supervisor coordinator, and unit `Plan`/`Apply`/`Verify`/`Revert`
for finishing remote CLI localhost sign-ins in the operator's local browser.

> **Scope note:** Real `systemd --user` and `launchd` `Supervisor` adapters,
> live `/proc` / `lsof` `ListenerProbe` implementations (AC-3 and AC-8), and
> the `wskit tunnel ...` CLI subcommands come from the CLI/wiring epic
> (`EPC-003`). In this unit package, supervisor lifecycle and listener-ownership
> checks are verified against fakes.

## Supported topologies

- **Single-account workstation (or person running agents in their own
  account):** Supported. On Linux, the unit installs the `tunnel/alias` file
  (creating the `0700` tunnel run directory on `Apply` when absent; real-engine
  missing-parent backup handling lands with `EPC-005`) and the marked `BROWSER`
  block in `~/.zshenv` (active only when `SSH_CONNECTION` is set, requiring the
  `wskit-browser-hook` symlink to exist first). On macOS, the unit applies the
  client side only (`~/.ssh/config` top quoted `Include` +
  `~/.ssh/config.d/agent-workstations`); the workstation hook is Linux-only and
  skipped with a notice.
- **Separate agent account:** `Plan` returns `skipped` with a recorded
  capability gap (the hook store is private to the agent account while `fetch`
  runs as the human over SSH).

## Security guarantees (`SPC-002`)

- **Loopback-only forwarding:** Reads `redirect_uri` from the URL's query
  string only. A forward opens only when its host is strictly `localhost`,
  `127.0.0.1`, or `::1` and its port is in `1024..65535`; otherwise the browser
  opens with no forward.
- **URL never printed:** `HandleStore.Hook` writes the URL to a `0600` file in
  the `0700` tunnel run folder under a 128-bit random base32 handle and prints
  only the client command and `WSKIT-TUNNEL v1` signal line. `Fetch` claims
  each handle atomically via `os.Rename` (`HANDLE.claimed`), deletes the secret
  bytes immediately, and writes a secret-free `.used` tombstone so a second
  fetch returns `ErrHandleAlreadyUsed`.
- **Pre-`ssh` acknowledgement & spoof-proof readiness:** The supervisor job
  writes `AckRecord` (exact job name and deadline) before starting `ssh`, then
  writes `PIDRecord` after `ssh` starts. `Client.Auth` opens the browser only
  after `AckRecord` matches the exact requested deadline, the local `ssh -E`
  log matches `^debug1: Local connections to (127.0.0.1|localhost|[::1]|::1):PORT`,
  AND `ListenerProbe` proves that the local `ssh` PID owns the listening socket.
- **Dual-family port check & `flock` lock:** `DefaultPortChecker` probes both
  `127.0.0.1` and `[::1]` and fails closed if either is in use. Per-port locks
  use `flock`, and `RecoverStaleJob` fails closed on `Supervisor.Alive` errors.

## How to verify and undo

- **Verify:** Once live CLI wiring lands under `EPC-003`, run
  `wskit browser-tunnel verify` to check the alias file and `~/.zshenv` hook
  block (Linux) or SSH config include and workstations file (macOS).
- **Undo:** Once live CLI wiring lands under `EPC-003`, run
  `wskit browser-tunnel revert` to restore `~/.zshenv` or `~/.ssh/config`
  byte-for-byte with original mode/owner and remove created files.
