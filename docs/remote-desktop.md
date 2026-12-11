# Remote desktop unit: session mode, privacy, and firewall-gated release

[Documentation home](README.md) · [Network, remote access, and files](08-network-remote-access-and-files.md)

The `remote-desktop` unit (`EPC-017`, `TSK-048`, root scope, depends on
`packages` and `firewall`, waits for the `s5-disarm` barrier) runs on Linux
(`stage = "remote"` in `registry/units.toml`) to configure NoMachine for
physical-session sharing and privacy while keeping `nxserver` masked until the
firewall is active and S5 is disarmed. On macOS (`stage.macos = "-"` in
`registry/units.toml`), this package is guidance-and-check-only: Screen Sharing
is enabled manually via System Settings and verified against firewall and
lock-on-disconnect requirements.

> **Live-host proof (`TSK-048` AC-5):** Automated unit and real-engine tests
> prove the configuration, firewall/S5 gates, rollback, `Resume`, and `Revert`
> with fakes; the end-to-end live Linux desktop journey run (connecting to an
> active console session and verifying blanking/locking on physical hardware)
> is an owner/host-proof follow-up.

## Session modes (`remote_desktop.mode`)

- **`physical` (default):** Sets `CreateDisplay 0` in `/usr/NX/etc/server.cfg`
  and `PhysicalDesktopSharing 1` in `/usr/NX/etc/node.cfg`. Connecting remotely
  attaches to the existing local console session so one account never runs two
  desktops, duplicate audio stacks, or a second keyring daemon.
- **`virtual` (Linux headless only):** Sets `CreateDisplay 1` and
  `PhysicalDesktopSharing 0`. `Plan` and `Apply` warn that the login keyring
  stays locked in a virtual desktop (requiring manual unlock) and warn never to
  log in locally at the console while a virtual session is active.
- **macOS:** Screen Sharing and NoMachine always share the physical console
  session. Setting `remote_desktop.mode = virtual` on macOS is refused
  (`ErrUnsupportedMode`).

## Privacy controls (`remote_desktop.privacy`)

Enabled by default on work machines (`machine.context = work`), disabled by
default on personal machines (`machine.context = personal`):

- **Linux NoMachine:** Sets `EnableScreenBlanking 1`,
  `EnableScreenBlankingEffect 0` (plain blank without a fade loop), and
  `EnableLockScreen 1` in both `server.cfg` and `node.cfg`.
  - **Wayland limit:** On Wayland, NoMachine screen blanking hides the physical
    display and locks on disconnect, but does not block local keyboard or
    pointer input.
- **macOS Screen Sharing:** Plain Screen Sharing does not provide curtain mode
  without Apple Remote Desktop or MDM. Enable lock on disconnect and treat
  physical privacy accordingly.

## Firewall and S5 disarm gate

On Linux, `nxserver` stays masked during installation. `Plan` blocks and
`Apply` refuses (`ErrFirewallRequired` / `ErrS5DisarmRequired`) until both the
host firewall is active (default-deny inbound) and the S5 dead-man disarm
barrier has completed.

## Client setup guides

Sanitised client screenshots for both guides are tracked under `TSK-049`.

### Linux workstation via NoMachine client

1. Open the NoMachine client and create a connection to the workstation's
   mesh-VPN address on port `4000` (protocol `NX`).
2. Sign in with the human account that owns the desktop session.
3. In **Connection settings > Display**, select **Resize remote screen** (or
   **Fit to window**) and confirm the session attaches to the existing physical
   desktop (no second desktop prompt).
4. **Verify:** Confirm the workstation's physical display goes blank without a
   fade loop while connected, and locks immediately on disconnect.
5. **Undo:** Remove the saved connection in the NoMachine client; on the host,
   revert the unit (below).

### macOS workstation via Screen Sharing

1. On the Mac host, open **System Settings > General > Sharing** and enable
   **Screen Sharing** for the authorised human account only.
2. On the client Mac, open **Screen Sharing** (`vnc://<mesh-vpn-address>`) and
   choose the display mode:
   - **Standard mode:** Shows the remote screen at its own resolution scaled
     into the window. Works over lower bandwidth and any hardware pair.
   - **High Performance mode:** Requires Apple silicon on both sides, macOS 14
     or later, UDP ports `5900` to `5902` reachable over the mesh-VPN, and
     roughly 75 Mbps (wired preferred). Uses a virtual display sized by the
     **Dynamic Resolution** toolbar button, capped at `3840x2160` (or
     `1920x1080` HiDPI), so ultrawide 5K2K monitors cannot be matched 1:1.
3. Enable screen lock on sleep/disconnect in **System Settings > Lock Screen**
   (curtain mode is unavailable in plain Screen Sharing without Apple Remote
   Desktop or MDM).
4. **Verify:** Connect from the client Mac, confirm the physical session is
   shared, and disconnect to confirm the screen locks.
5. **Undo:** Turn off **Screen Sharing** in **System Settings > General >
   Sharing**.

## How to verify and undo

- **Verify:** Once live CLI wiring lands under `EPC-003`, run
  `wskit remote-desktop verify` to check `server.cfg`, `node.cfg`, active
  firewall, and unmasked/active `nxserver` (or Screen Sharing status on macOS).
- **Undo:** Once live CLI wiring lands under `EPC-003`, run
  `wskit remote-desktop revert` to restore `server.cfg` and `node.cfg`
  byte-for-byte from their verified backups, restore `nxserver` service state,
  and reload if active.
