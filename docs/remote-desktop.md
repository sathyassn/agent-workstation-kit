# Remote desktop: mode, privacy, and guided client steps

[Documentation home](README.md) · [Network, remote access, and files](08-network-remote-access-and-files.md) · [Primary sources](11-primary-sources.md)

This page documents the `remote-desktop` unit's `remote_desktop.mode` and
`remote_desktop.privacy` defaults (TSK-048, EPC-017) and the guided client-side
steps on Linux and macOS.

## Mode and privacy defaults (`registry/presets.toml`)

| Setting | Default | Notes |
|---|---|---|
| `remote_desktop.mode` | `physical` when a person logs in locally; `virtual` on headless Linux machines | On Linux, `physical` sets `CreateDisplay 0` and `AvailableSessionTypes physical-desktop` with `StartKeyringDaemon 0` so remote sessions attach to the existing desktop with no second audio stack or keyring daemon. `virtual` (`CreateDisplay 1`) warns that the login keyring stays locked, gives the unlock path, and warns never to also log in locally. On macOS, `virtual` is refused because Screen Sharing and NoMachine always share the physical console session. |
| `remote_desktop.privacy` | `true` on work machines | On Linux NoMachine, sets `EnableScreenBlanking 1`, `EnableScreenBlankingEffect 0` (plain blank, no fade loop), and `EnableLockScreen 1` in `/usr/NX/etc/server.cfg` and `/usr/NX/etc/node.cfg`. On macOS, checks Screen Sharing curtain mode (where available) and lock on disconnect. |

### Platform limits and gaps

- **Wayland blanking limit (Linux):** On Wayland, `EnableScreenBlanking 1`
  blanks the physical display while a remote session is connected, but does not
  block local keyboard or mouse input.
- **macOS virtual mode:** Always refused; Screen Sharing and NoMachine share
  the physical console session.
- **macOS Screen Sharing curtain mode:** Requires Apple Remote Desktop / MDM
  curtain entitlement; lock-on-disconnect still applies when curtain mode is
  unavailable.

## Guided client steps: NoMachine client options (Linux and macOS)

Sanitised screenshots are tracked by TSK-049 under `docs/images/manual-steps/`
(pending TSK-049 capture/merge).

### Linux NoMachine client

- **Exact values:** Connect to the host's existing physical display; enable
  "Blank the physical screen" and "Lock the physical screen on disconnect" in
  NoMachine server/display preferences; disable virtual desktop creation.
- **Screenshot (pending TSK-049 capture):** `docs/images/manual-steps/nomachine-client.linux.png`

1. Open the NoMachine client on Linux and edit your workstation connection.
2. Under Display settings, keep resolution matched to the shared physical
   desktop (do not request a new virtual desktop).
3. Connect to the workstation and confirm you land on the same desktop session
   you see at the desk.
4. **Verify:** Check that only one audio stack and one keyring daemon are
   running, the physical monitor blanks cleanly (plain blank, no fade loop)
   while connected, and the workstation locks when you disconnect.
5. **Undo:** Restore `/usr/NX/etc/server.cfg` and `/usr/NX/etc/node.cfg` via
   `wskit revert remote-desktop` (which restores both files byte-for-byte).

### macOS NoMachine client

- **Exact values:** Same physical-display sharing and plain blanking/lock
  options as Linux; disable virtual desktop creation.
- **Screenshot (pending TSK-049 capture):** `docs/images/manual-steps/nomachine-client.macos.png`

1. Open the NoMachine client on macOS and edit your workstation connection.
2. Under Display settings, select physical desktop sharing and confirm virtual
   desktop creation is off.
3. Connect to the workstation and verify the physical screen blanks while
   connected.
4. **Verify:** Confirm the session shares the console desktop with no duplicate
   keyring prompt and locks the screen when you disconnect.
5. **Undo:** Run `wskit revert remote-desktop` on the target host to restore
   the earlier NoMachine configuration files byte-for-byte.

## Guided client steps: macOS Screen Sharing (Standard vs High Performance)

When connecting from a client Mac to a remote Mac using macOS Screen Sharing,
choose the mode that fits your hardware, network, and monitor:

| Mode | Display & scaling behaviour | Requirements & limits |
|---|---|---|
| **Standard** | Shows the remote Mac's physical screen at its own resolution, scaled into the Screen Sharing window. | Works on any macOS version over TCP 5900; does not create a virtual display. |
| **High Performance** | Uses a virtual display that the **Dynamic Resolution** toolbar button sizes to the client window. | Needs Apple silicon on both sides, macOS 14 or later, UDP 5900 to 5902, about 75 Mbps (wired Ethernet preferred). Capped at **3840x2160** or **1920x1080 HiDPI**, so ultrawide **5K2K** monitors cannot be matched one to one. |

### Selecting Screen Sharing mode on macOS

- **Exact choice:** `Standard` (for Intel Macs, lower bandwidth, or exact
  physical display) or `High Performance` (when both Macs are Apple silicon on
  macOS 14+ with UDP 5900–5902 and ~75 Mbps wired bandwidth).
- **Screenshot (pending TSK-049 capture):** `docs/images/manual-steps/macos-screen-sharing-mode.macos.png`

1. Open the **Screen Sharing** app on the client Mac and select your remote
   Mac.
2. In the connection dialog, choose **High Performance** (if both Macs meet the
   Apple silicon / macOS 14+ / UDP 5900–5902 / ~75 Mbps requirements) or
   **Standard**.
3. If using High Performance mode, click the **Dynamic Resolution** toolbar
   button to size the virtual display to your window (up to 3840x2160 or
   1920x1080 HiDPI).
4. **Verify:** Confirm the remote desktop renders smoothly, curtain mode is
   active if available on the host, and the remote Mac locks automatically when
   you disconnect.
5. **Undo:** Disconnect and reconnect choosing the other Screen Sharing mode in
   step 2; disable Screen Sharing in System Settings > General > Sharing on the
   host to revoke remote access.
