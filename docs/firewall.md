# Firewall unit: default-deny rules, mDNS policy, and dead-man gate

[Documentation home](README.md) · [Security and resources](07-security-and-resources.md)

The `firewall` unit (`EPC-015` Unit 1, `TSK-038`, root scope, depends on
`packages` and conditionally `mesh-vpn` when remote access is enabled) manages
default-deny inbound firewall rules and explicit multicast DNS (`5353/udp`)
policy on both Linux and macOS under the EPC-015 dead-man timer.

## mDNS setting (`firewall.mdns`)

`firewall.mdns` accepts `off` (default on work machines), `on`, or
`on-interfaces` (paired with a non-empty `firewall.mdns_interfaces` list). Any
mesh-VPN interface (`tailscale0`, etc.) in `firewall.mdns_interfaces` is
refused at validation with the field path.

- **What stops working when `off`:** Automatic printer, AirPlay, and cast
  discovery stop working. Printers added by hand keep working.
- **Linux (UFW + Avahi):**
  - Every mode keeps `5353/udp` off the mesh-VPN interface in UFW, preserves any
    existing operator entries in `deny-interfaces` while ensuring
    `<mesh_interface>` is included under `[server]`, and sets
    `publish-workstation=no` under `[publish]` in `/etc/avahi/avahi-daemon.conf`.
  - `UFWController.Apply` contract: production UFW implementations manage only
    the default policies (`deny` incoming/routed, `allow` outgoing), the
    mesh-VPN SSH rule, and kit-managed `5353/udp` rules; unrelated operator UFW
    rules outside this model must be preserved untouched.
  - `off`: allows no `5353/udp` rule in UFW, removes `allow-interfaces`, and
    stops and disables `avahi-daemon`.
  - `on`: allows `5353/udp` on every non-mesh LAN interface present at apply
    and sets Avahi `allow-interfaces` to that list (omitting `allow-interfaces`
    when no non-mesh LAN interfaces are present). A LAN interface added after
    apply is reported as drift by `Verify` and `Status`.
  - `on-interfaces`: allows `5353/udp` and sets Avahi `allow-interfaces` only
    for the named non-mesh interfaces.
- **macOS (Application Firewall via `socketfilterfw`, `pf` never touched):**
  - `mDNSResponder` cannot be turned off and mDNS cannot be restricted per
    interface on macOS (recorded platform gaps).
  - `off`: enables Application Firewall stealth mode and blocks incoming
    connections for Bonjour-advertising services.
  - `on` and `on-interfaces`: disable stealth mode and allow Bonjour incoming
    connections (`on-interfaces` behaves as `on`, with the gap disclosed in
    `Plan` and `Apply`).

## Dead-man timer and mesh-VPN safety

- **Armed timer required (`EPC-015` AC-5):** When `network.remote_access=on`,
  `Apply` requires a run+boot-bound acknowledged dead-man arm bound to
  `tx.RunID()` (failing closed with `ErrDeadManRequired` otherwise). When
  `network.remote_access=off`, explicit console-only confirmation is required
  in both `Plan` and `Apply`.
- **Mesh-VPN preservation (`EPC-015` AC-2, AC-7):** On Linux, whenever a proven
  mesh-VPN SSH proof is present and the unit is not running in
  `network.remote_access=off` console-only mode, neither `Apply` nor `Revert`
  will install or restore UFW rules that sever the proven mesh-VPN SSH endpoint
  (`ErrMeshListenerSevered`).
- **Disarm next (`EPC-015` AC-9):** After `Apply` under the dead-man timer,
  prove SSH connectivity over the mesh-VPN path and run `wskit disarm`.

## How to verify and undo

- **Verify:** Once live CLI wiring lands under `EPC-003`, run
  `wskit firewall verify` to check UFW rules, `/etc/avahi/avahi-daemon.conf`,
  `avahi-daemon` state, and newly added LAN interfaces (or `socketfilterfw`
  state on macOS).
- **Undo:** Once live CLI wiring lands under `EPC-003`, run
  `wskit firewall revert` (under the dead-man timer, run-bound recovery claim,
  or console-only mode) to restore UFW rules, Avahi config (with original mode
  and owner) and daemon state, or macOS Application Firewall state.
