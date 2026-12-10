# Remote desktop: mode, privacy, and guided client steps

[Documentation home](README.md) · [Network, remote access, and files](08-network-remote-access-and-files.md) · [Primary sources](11-primary-sources.md)

This page documents the `remote-desktop` unit's `remote_desktop.mode` and
`remote_desktop.privacy` defaults (TSK-048, EPC-017) and the guided client-side
steps on Linux and macOS.

## Mode and privacy defaults (`registry/presets.toml`)

| Setting | Default | Notes |
|---|---|---|
| `remote_desktop.mode` | `physical` when a person logs in locally; `virtual` on headless Linux machines | On Linux, `physical` sets `CreateDisplay 0` and `PhysicalDesktopSharing 1` in `/usr/NX/etc/server.cfg` plus `AvailableSessionTypes physical-desktop` in `/usr/NX/etc/node.cfg` so remote sessions attach to the existing desktop with no second audio stack or keyring daemon. `virtual` (`CreateDisplay 1`) is allowed only on headless Linux machines (refused when local login is present), warns that the login keyring stays locked, gives the unlock path, and warns never to also log in locally. On macOS, `virtual` is refused because Screen Sharing and NoMachine always share the physical console session. |
| `remote_desktop.privacy` | `true` on work machines | Sets `EnableScreenBlanking 1`, `EnableScreenBlankingEffect 0` (plain blank, no fade loop), and `EnableLockScreen 1` in NoMachine `server.cfg` and `node.cfg` (`/usr/NX/etc/` on Linux; `/Applications/NoMachine.app/Contents/Frameworks/etc/` on macOS when NoMachine is installed) and restarts `nxserver`. On macOS, also checks Screen Sharing curtain mode (where available) and lock on disconnect. |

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

- **Exact values:** Connect to the host's existing physical display; in the
  in-session NoMachine menu (**Ctrl+Alt+0** > **Display**), select **Resize
  remote display** or **Scale to window** without requesting a new virtual
  desktop.
- **Screenshot (pending TSK-049 capture):** `docs/images/manual-steps/nomachine-client.linux.png`

1. Open the NoMachine client on Linux and open or edit your workstation `.nxs`
   connection profile.
2. Connect to the workstation; confirm you attach directly to the existing
   console desktop (do not choose "Create a new virtual desktop").
3. Press **Ctrl+Alt+0** > **Display** and confirm the display mode fits your
   monitor cleanly.
4. **Verify:** Check that only one audio stack and one keyring daemon are
   running, the physical monitor blanks cleanly (plain blank, no fade loop)
   while connected, and the workstation locks when you disconnect.
5. **Undo (client):** Press **Ctrl+Alt+0** > **Display** and reset the scaling
   or resolution choice (or delete and recreate the `.nxs` connection profile
   in `~/Documents/NoMachine/`). To undo server-side config on the host, run
   `wskit revert remote-desktop`.

### macOS NoMachine client

- **Exact values:** Connect to the host's existing physical display; in the
  in-session NoMachine menu (**Ctrl+Alt+0** or top-right peel > **Display**),
  select your preferred display scaling without requesting a virtual desktop.
- **Screenshot (pending TSK-049 capture):** `docs/images/manual-steps/nomachine-client.macos.png`

1. Open the NoMachine client on macOS and open or edit your workstation `.nxs`
   connection profile.
2. Connect to the workstation and confirm you attach directly to the existing
   console desktop.
3. Open the in-session menu (**Ctrl+Alt+0** or top-right page peel) >
   **Display** and select your preferred scaling.
4. **Verify:** Confirm the session shares the console desktop with no duplicate
   keyring prompt, the physical screen blanks while connected, and the host
   locks on disconnect.
5. **Undo (client):** Open the in-session **Display** menu and reset scaling
   (or remove the `.nxs` profile from `~/Documents/NoMachine/`). To undo
   server-side config on the host, run `wskit revert remote-desktop`.

## Guided client steps: macOS Screen Sharing (Standard vs High Performance)

When connecting from a client Mac to a remote Mac using macOS Screen Sharing,
choose the mode that fits your hardware, network, and monitor:

| Mode | Display & scaling behaviour | Requirements & limits |
|---|---|---|
| **Standard** | Shows the remote Mac's physical screen at its own resolution, scaled into the Screen Sharing window. | Works on any macOS version over TCP 5900; does not create a virtual display. |
| **High Performance** | Uses a virtual display that the **Dynamic Resolution** toolbar button sizes to the client window (requires selecting **one virtual display**, not two). | Needs Apple silicon on both sides, macOS 14 or later, UDP 5900 to 5902, about 75 Mbps (wired Ethernet preferred). Capped at **3840x2160** or **1920x1080 HiDPI**, so ultrawide **5K2K** monitors cannot be matched one to one. |

### Selecting Screen Sharing mode on macOS

- **Exact choice:** `Standard` (for Intel Macs, lower bandwidth, or exact
  physical display) or `High Performance` with **one virtual display** (when
  both Macs are Apple silicon on macOS 14+ with UDP 5900–5902 and ~75 Mbps
  wired bandwidth).
- **Screenshot (pending TSK-049 capture):** `docs/images/manual-steps/macos-screen-sharing-mode.macos.png`

1. Open the **Screen Sharing** app on the client Mac and select your remote
   Mac.
2. In the connection dialog, choose **High Performance** with **1 Virtual
   Display** (if both Macs meet the Apple silicon / macOS 14+ / UDP 5900–5902 /
   ~75 Mbps requirements) or **Standard**.
3. If using High Performance mode with one virtual display, click the **Dynamic
   Resolution** toolbar button to size the virtual display to your window (up
   to 3840x2160 or 1920x1080 HiDPI).
4. **Verify:** Confirm the remote desktop renders smoothly, curtain mode is
   active if available on the host, and the remote Mac locks automatically when
   you disconnect.
5. **Undo:** Disconnect and reconnect choosing the other Screen Sharing mode in
   step 2; disable Screen Sharing in System Settings > General > Sharing on the
   host to revoke remote access.
