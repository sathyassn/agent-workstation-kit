# Browser tunnel unit: loopback-only remote sign-in tunnel

[Documentation home](README.md) · [Network, remote access, and files](08-network-remote-access-and-files.md)

The `browser-tunnel` unit (`EPC-006`, `SPC-002`, user scope) finishes remote
CLI localhost sign-ins in the operator's local browser over a loopback-only,
deadline-bounded SSH forward without ever printing the sign-in URL or trusting
workstation output.

## Supported topologies

- **Single-account workstation (or person running agents in their own
  account):** Supported. On Linux, the unit installs the `tunnel/alias` file
  and the marked `BROWSER` block in `~/.zshenv` (active only when
  `SSH_CONNECTION` is set). On macOS, the unit applies the client side only
  (`~/.ssh/config` top `Include` + `~/.ssh/config.d/agent-workstations`); the
  workstation hook is Linux-only and skipped with a notice.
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
  each handle atomically via `os.Rename` (`HANDLE.claimed`) and deletes it
  immediately.
- **Spoof-proof readiness:** `Client.Auth` opens the browser only after BOTH
  the local `ssh -E` log reports a loopback forward AND `ListenerProbe` proves
  that the local `ssh` PID owns the listening socket.
- **Supervisor watchdog & per-port lock:** Each tunnel runs under a user
  supervisor job (`systemd --user` / `launchd`) that writes its JSON
  acknowledgement before `ssh` starts and terminates `ssh` at the deadline
  (default `600s`, range `30..3600s`) even if the client dies. A per-port lock
  and bind check refuse ports already in use.

## How to verify and undo

- **Verify:** Once live CLI wiring lands under `EPC-003`, run
  `wskit browser-tunnel verify` to check the alias file and `~/.zshenv` hook
  block (Linux) or SSH config include and workstations file (macOS).
- **Undo:** Once live CLI wiring lands under `EPC-003`, run
  `wskit browser-tunnel revert` to restore `~/.zshenv` or `~/.ssh/config`
  byte-for-byte with original mode/owner and remove created files.
