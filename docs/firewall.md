# Firewall unit: mDNS (5353/udp) controls

[Documentation home](README.md) · [Security and resources](07-security-and-resources.md) · [Primary sources](11-primary-sources.md)

This page explains the `firewall` unit's `firewall.mdns` setting on Linux and
macOS, what stops working when mDNS is off, the macOS platform gaps, and how to
verify and undo changes.

## Default and allowed values

By default (`registry/presets.toml`, `[defaults.firewall]`), `firewall.mdns` is
`off` on work machines. Every change previews first and applies under the
EPC-015 dead-man timer rules.

| Value | Meaning | `firewall.mdns_interfaces` |
|---|---|---|
| `off` (default) | Keep mDNS (5353/udp) closed. | Must be unset/empty. |
| `on` | Allow mDNS on every non-mesh LAN interface present at apply. | Must be unset/empty. |
| `on-interfaces` | Allow mDNS only on the named trusted LAN interfaces. | Required non-empty list; mesh-VPN interfaces (such as `tailscale0` or `wg0`) are refused. |

### What stops working when `firewall.mdns` is `off`

- Automatic local-network discovery stops working: automatic printer discovery,
  AirPlay, and cast discovery.
- Printers added by hand (by IP address or hostname) keep working.
- On Linux, mesh-VPN interfaces never allow mDNS under any setting; on macOS,
  Application Firewall cannot filter mDNS per interface (see recorded gaps
  below).

## Linux behaviour (UFW + Avahi)

On Linux, the `firewall` unit manages three surfaces together:

1. **UFW (`5353/udp`):**
   - Always denies `5353/udp` on every mesh-VPN interface.
   - `off`: leaves no kit UFW rule allowing `5353/udp`.
   - `on`: allows `5353/udp` on every non-mesh LAN interface present at apply.
   - `on-interfaces`: allows `5353/udp` only on the named LAN interfaces.
2. **`/etc/avahi/avahi-daemon.conf`:**
   - Always sets `publish-workstation=no` under `[publish]`.
   - Always lists mesh-VPN interfaces in `deny-interfaces` under `[server]`.
   - Sets `allow-interfaces` under `[server]` to empty (`off`), all non-mesh LAN
     interfaces (`on`), or the named interfaces (`on-interfaces`).
3. **`avahi-daemon` systemd unit:**
   - `off`: stopped and disabled.
   - `on` / `on-interfaces`: enabled and running.

When `firewall.mdns` is `on`, adding a new LAN interface after apply is
reported as drift by `wskit verify firewall` and `wskit doctor`.

## macOS behaviour (Application Firewall) and recorded gaps

On macOS, the `firewall` unit uses the built-in Application Firewall
(`socketfilterfw`) and **never touches `pf`**:

- **`off`:** enables Application Firewall stealth mode (`--setstealthmode on`)
  and blocks incoming connections for Bonjour-advertising services.
- **`on` and `on-interfaces`:** disables stealth mode (`--setstealthmode off`)
  and allows incoming Bonjour connections.

### Recorded macOS gaps

1. **`mDNSResponder` cannot be turned off** on macOS without breaking system
   name resolution and networking.
2. **No per-interface mDNS filtering:** macOS Application Firewall cannot limit
   mDNS to specific interfaces, so `firewall.mdns = "on-interfaces"` behaves as
   `on` (shown in `wskit plan firewall`).

## How to verify

- Run `wskit verify firewall` or `wskit doctor`. The doctor reports the
  configured `firewall.mdns` value as approved when live state matches, and
  fails on any unexplained/unscoped `5353/udp` rule or mesh-VPN exposure.
- Manual spot checks:
  - **Linux:** `sudo ufw status verbose`, inspect `/etc/avahi/avahi-daemon.conf`,
    and `systemctl is-active avahi-daemon`.
  - **macOS:** `/usr/libexec/ApplicationFirewall/socketfilterfw --getstealthmode`
    and `--getblockall`.

## How to undo

- Run `wskit revert firewall` (under the EPC-015 dead-man timer when remote
  access is enabled). Revert restores the earlier UFW rules,
  `/etc/avahi/avahi-daemon.conf` bytes, and `avahi-daemon` state on Linux, or
  the exact earlier Application Firewall state on macOS.
