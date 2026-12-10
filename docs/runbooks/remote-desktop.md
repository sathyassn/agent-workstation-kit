# Remote desktop mode, privacy and client settings

[Documentation home](../README.md) · [Network, remote access, and files](../08-network-remote-access-and-files.md) · [Remote Mac](remote-mac.md)

After applying the `remote-desktop` unit (`internal/units/remotedesktop/`),
restarting the NoMachine server so changes take effect, and completing the
manual client steps below, a person connecting remotely to a workstation they
also use at the desk shares that same physical desktop, has no second audio
stack or keyring daemon, sees the physical screen blank while connected, and
leaves it locked after disconnecting.

## Mode, privacy and activation settings applied by the kit

Defaults live in `registry/presets.toml` (`[defaults.remote_desktop]`), with
primary vendor references in `registry/sources.toml`.

| Setting | Default | Linux (`NoMachine`) | macOS (`NoMachine` and `Screen Sharing`) |
|---|---|---|---|
| `remote_desktop.mode` | `physical` (local-login hosts); `virtual` only when `remote_desktop.headless = true` on Linux | `physical`: `CreateDisplay 0` in `/usr/NX/etc/server.cfg`. `virtual`: `CreateDisplay 1`, rejected unless `remote_desktop.headless = true`; warns that the keyring stays locked, gives the unlock path, and warns never to also log in locally. | Always `physical` (`CreateDisplay 0` in `/Applications/NoMachine.app/Contents/Frameworks/etc/server.cfg` when NoMachine is installed). `virtual` is always refused with the reason because Screen Sharing and NoMachine always share the physical console session. |
| `remote_desktop.privacy` | `true` for `work` machines; `false` for `personal` machines (opt-in or opt-out supported) | `EnableScreenBlanking 1` and `EnableScreenBlankingEffect 0` (plain blank, no fade loop) in `/usr/NX/etc/node.cfg`; `EnableLockScreen 1` in `/usr/NX/etc/server.cfg`. | Same NoMachine keys when NoMachine is installed. For Apple Screen Sharing, curtain blanking is available only in High Performance mode (same user) or Apple Remote Desktop (Remote Management); lock on disconnect has no server-side Screen Sharing toggle. |
| `remote_desktop.activate` | `restart` (`restart` or `handover`) | `restart`: runs `/etc/NX/nxserver --restart` during apply and revert so mode and privacy settings take effect (disconnects active remote sessions). `handover`: writes files only and prints `sudo /etc/NX/nxserver --restart`; verification reports activation pending until restarted. | Same activation rules using `/Applications/NoMachine.app/Contents/Frameworks/bin/nxserver --restart` when NoMachine is installed. |
| Single keyring daemon | Enforced by `physical` mode (`CreateDisplay 0`) plus host checks | Attaching to the console session avoids starting a second desktop, audio stack or `gnome-keyring-daemon`. Verification checks `/etc/pam.d/nx` for `pam_gnome_keyring.so auto_start` and verifies live daemon counts when observed. | macOS uses one OS-managed login Keychain per user without starting a second keyring daemon. |

### Recorded platform limits and gaps

- **Linux Wayland input limit:** on Wayland, NoMachine screen blanking hides the
  physical display output while connected, but it does **not** block local
  keyboard or pointer input. `EnableLockScreen 1` locks the session when you
  disconnect; physical desk access remains a separate control.
- **Linux `virtual` mode (headless only):** `remote_desktop.mode = "virtual"`
  is accepted only when `remote_desktop.headless = true`. A virtual display
  starts without unlocking the login keyring, so agent CLIs that read
  `gnome-keyring` hang until you unlock it (see
  [Unlock the keyring in Linux virtual mode](#unlock-the-keyring-in-linux-virtual-mode)).
  Never also log in locally on the physical console with the same account while
  `virtual` mode is active, or that account will run two desktop sessions,
  duplicate audio stacks and a second keyring daemon.
- **macOS Screen Sharing curtain and lock gaps:**
  - Verification fails closed when macOS Screen Sharing is disabled or its
    state is unknown; enable named-user Screen Sharing (or Remote Management)
    before relying on it.
  - Standard Screen Sharing has no built-in curtain mode. Curtain blanking
    requires either High Performance mode (same logged-in user on Apple silicon
    with macOS 14 or later on both sides) or Apple Remote Desktop (Remote
    Management). Screen Sharing and Remote Management cannot both be enabled.
  - Pressing `Escape` on a keyboard physically attached to the target Mac ends
    a Screen Sharing session (this shortcut does not apply under Apple Remote
    Desktop / Remote Management).
  - macOS Screen Sharing has no server-side lock-on-disconnect flag. Lock the
    remote screen before disconnecting, or set immediate screen lock on idle
    and sleep. Where NoMachine is installed on macOS, `EnableLockScreen 1`
    locks the Mac on NoMachine disconnect after `nxserver --restart`.

## NoMachine client options

The kit configures the server files (`server.cfg` and `node.cfg`) and restarts
NoMachine (or prints the restart hand-off), while NoMachine client preferences
live inside each operator's NoMachine client app and must be set once per
client device.

Screenshots for these panels are tracked in
[TSK-049](../../project-management/tasks/TSK-049.md) (planned paths noted in
each step below).

### macOS NoMachine client

Planned screenshots (TSK-049):
- `docs/images/manual-steps/nomachine-client-display-macos.png`
- `docs/images/manual-steps/nomachine-client-input-macos.png`
- `docs/images/manual-steps/nomachine-client-privacy-macos.png`

1. Open **NoMachine** on your Mac and connect to the workstation over
   Tailscale (for example `acme-ws-001` on port `4000`).
2. Press `Control+Option+0` (or peel the top-right page corner) to open the
   in-session menu, then open **Display**.
3. Set display sizing to **Fit to window** (exact value: `Fit to window`,
   with **Resize remote screen** unchecked) when sharing a workstation that
   also has a physical monitor at the desk, so reconnecting from a laptop does
   not scramble the desk monitor's layout. If the target has no desk monitor
   layout you need to preserve, select **Resize remote screen** instead.
4. Open **Display -> Change settings**, verify quality and frame rate fit your
   link, and leave **Disable client side hardware decoding** unchecked unless
   troubleshooting artefacts.
5. Return to the in-session menu and open **Input**. Check **Grab the keyboard
   input** (exact value: checked) when you want macOS/Linux window-manager
   shortcuts to reach the remote workstation; uncheck it to keep shortcuts on
   your local Mac.
6. Return to the in-session menu and open **Connection** (or verify on the
   host's NoMachine Server UI under **Settings -> Server -> Security**;
   planned screenshot `docs/images/manual-steps/nomachine-server-security-macos.png`).
   Confirm **Blank the physical screen when somebody connects** is **enabled**
   (`EnableScreenBlanking 1`), **Disable the shading effect when the screen is
   blanked** is **enabled** (`EnableScreenBlankingEffect 0`), and **Lock the
   physical screen on disconnect** is **enabled** (`EnableLockScreen 1`).
7. Disconnect normally through the menu (**Connection -> Disconnect**) so the
   server lock trigger fires cleanly.

**Verify:**
- Reconnect from your Mac while logged in at the Linux or Mac desk: you land on
  the exact same open windows, the physical display turns plain black with no
  fading animation while connected, and the physical screen shows the OS lock
  screen within seconds of disconnecting.
- On Linux, run `ps -u "$USER" -o comm= | sort | uniq -c` inside the session
  and confirm only one `gnome-keyring-daemon` and one audio daemon stack are
  running.

**Undo:**
1. Open the NoMachine in-session menu (`Control+Option+0`), open **Display**,
   and switch back from **Fit to window** to **Resize remote screen** (or the
   reverse).
2. Under **Input**, uncheck **Grab the keyboard input**.
3. To revert server-side mode and privacy files back to their pre-apply bytes
   and metadata, revert the `remote-desktop` unit (which refuses to overwrite
   any intervening operator edits and restarts `nxserver`).

### Linux NoMachine client

Planned screenshots (TSK-049):
- `docs/images/manual-steps/nomachine-client-display-linux.png`
- `docs/images/manual-steps/nomachine-client-input-linux.png`
- `docs/images/manual-steps/nomachine-server-security-linux.png`

1. Open **NoMachine** on your Linux client and connect over Tailscale to the
   target workstation (for example `acme-ws-001` on port `4000`).
2. Press `Ctrl+Alt+0` (or peel the top-right page corner) to open the
   in-session menu, then open **Display**.
3. Select **Fit to window** (exact value: `Fit to window`, with **Resize remote
   screen** unchecked) so connecting does not alter the physical desk display
   resolution.
4. Return to the in-session menu and open **Input**. Enable **Grab the keyboard
   input** (exact value: checked) when sending `Super`/`Alt+Tab` shortcuts to
   the remote desktop.
5. On the host's NoMachine Server UI (**Settings -> Server -> Security**;
   planned screenshot `docs/images/manual-steps/nomachine-server-security-linux.png`),
   verify the kit-managed values match `server.cfg` and `node.cfg` after
   `nxserver --restart`:
   - `CreateDisplay 0` (physical mode)
   - `EnableScreenBlanking 1`
   - `EnableScreenBlankingEffect 0`
   - `EnableLockScreen 1`
6. Close the session cleanly via **Connection -> Disconnect**.

**Verify:**
- Confirm the remote session attaches to your existing physical desktop without
  spawning a second `gnome-keyring-daemon` or second audio stack, the physical
  monitor blanks plain black with no fade loop while connected, and the host
  locks on disconnect.

**Undo:**
1. Open the in-session menu (`Ctrl+Alt+0`), reset **Display** to **Resize
   remote screen** and uncheck **Grab the keyboard input** under **Input**.
2. Revert the `remote-desktop` unit to restore `/usr/NX/etc/server.cfg` and
   `/usr/NX/etc/node.cfg` byte-for-byte with original ownership and mode and
   restart `nxserver`.

## macOS Screen Sharing: Standard against High Performance mode

When connecting from a Mac to a target Mac (for example `acme-mac-001`) using
Apple's built-in **Screen Sharing** app, choose the connection type explicitly.
Do not assume High Performance matches every monitor one to one.

| Property | Standard mode | High Performance mode |
|---|---|---|
| Hardware requirement | Any Mac | **Apple silicon on both sides** (client Mac and target Mac) |
| OS requirement | Supported macOS | **macOS 14 (Sonoma) or later** on both sides |
| Network ports | TCP `5900` | TCP `5900` plus **UDP `5900` to `5902`** |
| Network bandwidth | Works on lower bandwidth links | About **75 Mbps** sustained; **wired Ethernet preferred** |
| Display behaviour | Shows the remote Mac's physical screen at its own resolution, scaled into the Screen Sharing window | Uses a **virtual display** (`One virtual display` or `Two virtual displays`); **Dynamic Resolution** (resizing to match the client window) requires choosing **`One virtual display`** (`Two virtual displays` uses fixed resolutions) |
| Maximum resolution | Matches the target Mac's attached display (scaled into the window) | Capped at **3840x2160** (4K) or **1920x1080 HiDPI**; **ultrawide 5K2K monitors cannot be matched one to one** |
| Physical screen privacy (curtain) | No built-in curtain mode (physical display stays visible unless using Apple Remote Desktop / Remote Management) | Automatically blanks the physical display when connecting as the same user logged in at the physical console |
| Physical keyboard `Escape` | Ends the Screen Sharing session | Ends the Screen Sharing session |
| Lock on disconnect | No server-side toggle; lock before disconnecting or set immediate idle lock | No server-side toggle; lock before disconnecting or set immediate idle lock |

### Choosing Standard or High Performance in Screen Sharing (macOS client)

Planned screenshots (TSK-049):
- `docs/images/manual-steps/macos-screen-sharing-mode-macos.png`
- `docs/images/manual-steps/macos-screen-sharing-dynamic-resolution-macos.png`
- `docs/images/manual-steps/macos-screen-sharing-curtain-macos.png`

1. On the target Mac, verify named-user Screen Sharing is enabled under
   **System Settings -> General -> Sharing -> Screen Sharing** with **Allow
   access for: Only these users** listing the intended named user (never a
   legacy VNC password, and never alongside Remote Management). See
   [Remote Mac](remote-mac.md#verify-named-user-apple-screen-sharing).
2. On the viewing Mac, open the **Screen Sharing** app (in Spotlight, search
   `Screen Sharing`). Click the **+** button (or press `Command+N`), enter the
   target Mac's private Tailscale hostname (for example `acme-mac-001`), and
   click **Connect**.
3. **Sign in** with the allowed named user's account credentials on the target
   Mac when prompted.
4. After sign-in, select the **Screen Sharing Type** (planned screenshot
   `docs/images/manual-steps/macos-screen-sharing-mode-macos.png`), choosing
   one exact value:
   - **High Performance** when both Macs are Apple silicon running macOS 14 or
     later, UDP `5900` to `5902` is permitted over the private link with at
     least 75 Mbps (wired preferred), you want physical screen blanking for
     same-user sessions, and a display up to `3840x2160` or `1920x1080 HiDPI`
     fits your work.
   - **Standard** when either side is not Apple silicon or macOS 14+, when
     only TCP `5900` or lower bandwidth is available, or when you need to view
     the remote Mac's native physical monitor resolution (such as an ultrawide
     5K2K screen scaled into the window) rather than a 4K-capped virtual
     display.
5. In **High Performance** mode, select the High Performance **Display Type**
   and click **Continue**:
   - Choose **`One virtual display`** if you want **Dynamic Resolution**
     (Apple Screen Sharing only supports Dynamic Resolution with one virtual
     display). Once connected, click the **Dynamic Resolution** button in the
     Screen Sharing toolbar (exact value: toggled **on**; planned screenshot
     `docs/images/manual-steps/macos-screen-sharing-dynamic-resolution-macos.png`)
     so the virtual display resizes to match your Screen Sharing window within
     the `3840x2160` / `1920x1080 HiDPI` cap.
   - Choose **`Two virtual displays`** only if you specifically need dual
     virtual displays at fixed resolutions (Dynamic Resolution is not available
     with two virtual displays).
6. Before closing the Screen Sharing window, lock the remote Mac's screen
   (`Control+Command+Q` inside the remote session, or Apple menu -> **Lock
   Screen**) because Screen Sharing has no server-side lock-on-disconnect flag.

**Verify:**
- In **High Performance** mode with **`One virtual display`**: confirm one
  virtual display is active, the Screen Sharing window toolbar shows the
  **Dynamic Resolution** button active, the virtual display resizes when you
  drag the window (up to `3840x2160` or `1920x1080 HiDPI`), and the physical
  monitor attached to the target Mac turns blank while connected as the same
  logged-in user (planned screenshot
  `docs/images/manual-steps/macos-screen-sharing-curtain-macos.png`).
- In **High Performance** mode with **`Two virtual displays`**: confirm two
  fixed-resolution virtual displays are active and the physical monitor turns
  blank while connected as the same logged-in user (Dynamic Resolution is not
  offered in dual-display mode).
- In **Standard** mode: confirm the window displays the target Mac's physical
  screen at its own resolution scaled into the window.
- After pressing `Control+Command+Q` and disconnecting, confirm the target Mac
  is at the lock screen.

**Undo:**
1. Disconnect from Screen Sharing (`Command+Q` or close the window).
2. Reconnect, sign in, and pick the other **Screen Sharing Type** (`Standard`
   or `High Performance`) and virtual display option, or toggle **Dynamic
   Resolution** off in the toolbar.
3. On the target Mac, disable **System Settings -> General -> Sharing ->
   Screen Sharing** if remote GUI access is no longer needed.

## Unlock the keyring in Linux virtual mode

Use `remote_desktop.mode = "virtual"` only on headless Linux hosts with
`remote_desktop.headless = true` and no local console login. Never also log in
locally at the console with the same account while `virtual` mode is active.

Planned screenshot (TSK-049):
- `docs/images/manual-steps/passwords-and-keys-linux.png`

1. Connect to the headless Linux workstation over NoMachine.
2. Unlock the **Login** keyring for **your own desktop account** using one of
   these in-session methods:
   - **GUI:** open **Passwords and Keys** (`seahorse`), right-click **Login**,
     choose **Unlock**, and enter your account's keyring password (planned
     screenshot `docs/images/manual-steps/passwords-and-keys-linux.png`).
   - **Terminal inside the user's session:** run `gnome-keyring-daemon --unlock`
     and enter the keyring password on stdin from the terminal (never pass a
     password as a command argument).
3. **Separate shared agent account only:** if this workstation also uses a
   dedicated agent account (`agent-NN` or `agent-<person>`) under `agentctl`,
   unlock that separate agent account's keyring with:
   ```bash
   agentctl keyring-unlock
   ```
   Do not use `agentctl keyring-unlock` for your personal desktop account; it
   targets only the shared agent account's user manager.

**Verify:**
- Run a non-mutating keyring probe inside the session (for example checking
  that a secret-service lookup returns immediately instead of hanging) and
  confirm `ps -u "$USER" -o comm= | grep -c '^gnome-keyring-daemon$'` outputs
  `1`.

**Undo:**
- Lock the keyring again in **Passwords and Keys** (`seahorse` -> right-click
  **Login** -> **Lock**), or switch the workstation back to
  `remote_desktop.mode = "physical"` (with `remote_desktop.headless = false`)
  and re-apply the `remote-desktop` unit if a local console login is in use.
