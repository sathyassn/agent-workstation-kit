# Firewall unit (`firewall`)

[Documentation home](../README.md) · [Security and resources](../07-security-and-resources.md) · [Network and remote access](../08-network-remote-access-and-files.md)

The `firewall` unit runs in the `remote` stage as `root` on both Linux and macOS. It keeps incoming remote administration on the mesh-VPN interface (`tailscale0`) and makes multicast DNS (`5353/udp`) an explicit, previewed choice through the `firewall.mdns` setting.

Every firewall apply and revert requires:

- a reviewed plan approval digest;
- confirmed console recovery; and
- an armed dead-man rollback timer when remote access is enabled (or local console proof when remote access is off).

## The `mdns` setting

`firewall.mdns` accepts three values:

| Value | Meaning | Default |
|---|---|---|
| `off` | Close mDNS (`5353/udp`). | Default on work machines (`registry/presets.toml`, source `mdns-firewall-default`). |
| `on` | Allow mDNS on every non-mesh LAN interface present at apply time. | Explicit opt-in. |
| `on-interfaces` | Allow mDNS only on the non-empty list in `firewall.mdns_interfaces`. | Explicit opt-in. |

Validation refuses any other value on `firewall.mdns`, an empty list on `firewall.mdns_interfaces` when `on-interfaces` is selected, any loopback interface (`lo`, `lo0`), any duplicate or malformed interface name, or the mesh-VPN interface (`tailscale0` or any `tailscale*` interface).

### Default and what stops working when `off`

Work machines default to `firewall.mdns = "off"` so the host does not advertise itself or accept unsolicited LAN discovery unless explicitly enabled. `plan` prints the default, its reason and its source (`mdns-firewall-default` in `registry/sources.toml`), together with the user-visible effect:

- **Stops working when `off`:** automatic printer, AirPlay and cast discovery.
- **Keeps working when `off`:** printers added by hand (by IP address or hostname).

## Behaviour on Linux (UFW and Avahi)

On Linux, the unit manages kit-owned UFW rules (tagged `comment 'wskit:mdns'`), `/etc/avahi/avahi-daemon.conf`, and `avahi-daemon`.

Under **every** value (`off`, `on`, and `on-interfaces`):

- mDNS is kept off the mesh-VPN interface (`tailscale0`) in both UFW and Avahi (`deny-interfaces=tailscale0`, never listed in `allow-interfaces`);
- `publish-workstation=no` is set under `[publish]` in `/etc/avahi/avahi-daemon.conf`.

| Value | UFW (`5353/udp`) | `/etc/avahi/avahi-daemon.conf` | `avahi-daemon` |
|---|---|---|---|
| `off` | No kit rule allowing `5353/udp` (removes any kit-managed `5353/udp` rules). | `deny-interfaces=tailscale0`, `publish-workstation=no`, `allow-interfaces` omitted. | Stopped and disabled. |
| `on` | Allows `5353/udp` inbound on every non-mesh, non-loopback LAN interface present at apply time. | `allow-interfaces=<LAN list>`, `deny-interfaces=tailscale0`, `publish-workstation=no`. | Enabled and running. |
| `on-interfaces` | Allows `5353/udp` inbound only on the interfaces listed in `firewall.mdns_interfaces`. | `allow-interfaces=<named list>`, `deny-interfaces=tailscale0`, `publish-workstation=no`. | Enabled and running. |

Unrelated sections, comments and keys in `/etc/avahi/avahi-daemon.conf` are preserved.

## Behaviour on macOS (Application Firewall)

On macOS, the unit manages the Application Firewall through `/usr/libexec/ApplicationFirewall/socketfilterfw`. **`pf` is never touched.**

| Value | Application Firewall stealth mode | Bonjour-advertising services (`/usr/sbin/mDNSResponder`, `/usr/sbin/cupsd`) |
|---|---|---|
| `off` | Enabled (`--setstealthmode on`). | Incoming connections blocked (`--blockapp`). |
| `on` | Disabled (`--setstealthmode off`). | Incoming connections allowed (`--unblockapp`). |
| `on-interfaces` | Disabled (`--setstealthmode off`). | Incoming connections allowed (`--unblockapp`). |

### Recorded macOS gaps

macOS has two platform limits that `plan` states explicitly:

1. **Cannot disable `mDNSResponder`:** turning off `mDNSResponder` breaks macOS system name resolution, so the daemon stays running and `off` uses Application Firewall stealth mode and incoming blocks instead.
2. **No per-interface mDNS restriction:** macOS cannot limit mDNS to chosen LAN interfaces, so `on-interfaces` behaves as `on`.

## How to verify

The Go `firewall` unit (`internal/units/firewall`) implements `Plan`, `Apply`, `Verify`, `Audit`, `Revert`, and `Status`. The top-level `wskit` CLI subcommands (`wskit firewall ...` and `wskit doctor`) remain stubbed until EPC-003 and EPC-022 wire them; until then, verify through the unit's `Verify` and `Audit` methods or the Linux host audit script below.

- **Go unit `Verify` and `Audit` (`internal/units/firewall`):**
  - On Linux, `Verify` and `Audit` read live `ufw show added`, `/etc/avahi/avahi-daemon.conf`, `systemctl is-enabled` / `is-active avahi-daemon`, and the current non-mesh, non-virtual LAN interfaces. During `Apply`, `firewall.mdns = "on"` re-checks live LAN interfaces and refuses with `ErrPlanDrift` if the interface set changed since `Plan` was approved. After apply, if a new LAN interface appears, `Verify` reports it as drift (`stale`).
  - On macOS, `Verify` and `Audit` read live `socketfilterfw --getglobalstate`, `--getstealthmode`, and `--listapps` (including application paths containing spaces).
  - Both report the configured `mdns` value as approved when live state matches, and fail on any open `5353/udp` rule that the setting does not explain (including any rule on `tailscale0` or on `any` interface).
- **Linux host audit script (`scripts/validate-host.sh`):** fails closed unless UFW is active, persisted UFW rules match the declared policy, live `5353/udp` allow rules exist for every declared interface, `/etc/avahi/avahi-daemon.conf` matches (when present for `off`, and required for `on`/`on-interfaces`), and `avahi-daemon` systemd state is determinable and matches; only when every check passes does it report the setting as approved:

  ```bash
  # Default (mdns = off): fails on inactive UFW, any inbound 5353/udp allow rule,
  # an unreadable systemd state, or an active/enabled avahi-daemon
  sudo /bin/bash /opt/agent-workstation-kit/scripts/validate-host.sh AGENT_ACCOUNT

  # Approved on-interfaces (for example eth0): verifies active UFW, 5353/udp on eth0,
  # avahi config and active/enabled avahi-daemon
  sudo /bin/bash /opt/agent-workstation-kit/scripts/validate-host.sh \
    --mdns-mode on-interfaces --mdns-interface eth0 AGENT_ACCOUNT
  ```

## How to undo (revert)

`Unit.Revert` runs under the same EPC-015 approval digest, console-recovery and dead-man/console-proof guard as `Unit.Apply`, loading the pre-apply snapshot persisted on disk (`StateDir`, defaulting to `/var/lib/agent-workstation-kit/firewall`) so revert works from a fresh process using the receipt's `PlanDigest`:

- **Linux:** replays the pre-apply UFW rule list in its original order and precedence, restores `/etc/avahi/avahi-daemon.conf` byte for byte (or removes it if it did not exist before apply), and restores the earlier `avahi-daemon` systemd unit-file state (`enabled`, `enabled-runtime`, `disabled`, `masked`, `masked-runtime`, `static`, `indirect`) and active state (including preserving a captured masked-but-active state by reconciling active state before re-applying the mask).
- **macOS:** restores the pre-apply Application Firewall global state, stealth mode, and application allow/block list (removing entries added by apply and preserving paths containing spaces) via `socketfilterfw`. `pf` is never touched.
