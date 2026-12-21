# VPN unit

[Documentation home](README.md)

The `vpn` unit routes named destinations through a split-tunnel VPN, so a
machine can reach services that only accept the office address. One unit
serves every fleet. The fleet supplies a provider profile, the tunnel
interface name and a list of typed destinations, all as names. The design is
in [ADR 0005, section 10c](design/setup-architecture.md#10c-vpn-unit-wskit-vpn-wave-a)
and the work is tracked in epic EPC-007.

Status: the unit's Go package (`internal/units/vpn/`) is built and tested on
Linux and macOS. It is not yet wired to the `wskit vpn` command, and it does
not yet configure the tunnel itself; see [Not built yet](#not-built-yet).

## What it does

| Verb | What happens | Changes the machine |
|---|---|---|
| plan | Validates the config and lists the three targets: the route set, the resolved record and the status file. Reads no network. | No |
| apply | Resolves each destination, checks every address, arms the dead-man timer, changes routes, then writes the resolved record and the status file. | Yes |
| verify | Checks that the resolved record was written by this plan, that every resolved route is present, that no extra route of the unit's sits on the tunnel interface, and that the status file meets its schema and is no older than 15 minutes. | No |
| status | Reports drift by destination name: missing routes, unexpected routes, a missing, malformed or stale status file, and addresses last resolved more than 24 hours ago. | No |
| revert | Returns to where the unit was before the apply in the receipt: the previous resolved record, its routes and its status, or no routes and no files when that apply was the first. Arms the dead-man timer before any route change. | Yes |

A second apply on an unchanged machine changes nothing and does not arm the
timer. It rewrites the status file once that file is more than 7.5 minutes
old, and the resolved record once its addresses were resolved more than 12
hours ago, so neither goes stale while applies keep coming.

### Revert

The resolved record keeps the eight records before it. A revert matches the
receipt to the current record by the digest the apply wrote, then puts back
the record before it, with its routes and status. A receipt that did not
write the current record is refused and nothing changes; revert the newer
applies first. A revert past the eighth earlier record is refused too,
because that state is no longer known. A receipt that only refreshed the
resolution time leaves the record as it is.

The record is written last. A revert that stops part-way leaves the record
of the apply it undoes, so the next run of the same revert reaches the same
target. A repeated revert finds the restored record marked with the digest
it undid and changes nothing.

### Plans across processes

A plan is accepted only by the process that made it, after `Plan` for the
same config. A new process, such as a resumed run, plans the same config
again; on the same machine state it gets the same plan, ID and digest, and
the unit then accepts it.

The unit runs as root (scope `root`), depends on `packages`, and waits for
the S5 group's disarm (`s5-disarm` in `registry/units.toml`).

## Config

All keys sit under `network.vpn.`. Values are names, switches or numbers. A
value that parses as an address or a prefix is refused, so tracked config
never holds an address.

| Key | Value | Default |
|---|---|---|
| `network.vpn.enabled` | `true` or `false` | `false` (the plan is `skipped`) |
| `network.vpn.provider` | `ipsec-ikev1-xauth-psk` or `ipsec-ikev2` | none, required |
| `network.vpn.interface` | the tunnel interface name, up to 15 characters | none, required |
| `network.vpn.destinations` | comma-separated destination names | none, at least one |
| `network.vpn.max_routes` | route cap, 1 to 256 | 64 |

Each destination `NAME` (lowercase letters, digits and `-`) has these keys:

| Key | Value |
|---|---|
| `network.vpn.destination.NAME.kind` | `dns`, `srv` or `cloud-cluster` |
| `network.vpn.destination.NAME.targets` | comma-separated host names (`dns`), SRV owner names (`srv`) or project names (`cloud-cluster`) |
| `network.vpn.destination.NAME.check_port` | the port a status check uses, 1 to 65535 |
| `network.vpn.destination.NAME.include`, `.exclude` | cluster names, for `cloud-cluster` only |

An unknown key under `network.vpn.` is refused, so a typo cannot silently
drop a destination. Example, with neutral names:

```toml
"network.vpn.enabled" = "true"
"network.vpn.provider" = "ipsec-ikev2"
"network.vpn.interface" = "xfrm0"
"network.vpn.destinations" = "api,db"
"network.vpn.destination.api.kind" = "dns"
"network.vpn.destination.api.targets" = "api.example.org"
"network.vpn.destination.api.check_port" = "443"
"network.vpn.destination.db.kind" = "srv"
"network.vpn.destination.db.targets" = "_db._tcp.example.org"
"network.vpn.destination.db.check_port" = "5432"
```

The `dns` and `srv` sources use the system resolver.

A `cloud-cluster` destination covers every cluster in each target project,
so a cluster created later is routed without a config change. The GKE
source runs `gcloud container clusters list --project PROJECT
--format=json(name,endpoint)`, which lists clusters in every location and
prints only each cluster's name and control plane endpoint, and routes that
endpoint. It runs only through a command runner the caller supplies; with
no runner it refuses and starts no process. The caller is meant to run it
inside the engine's containment as a named user's login and to pass only
`HOME`, `PATH` and `CLOUDSDK_CONFIG`; the source does not filter the
environment itself. With `include`, only the named clusters are kept;
`exclude` drops the named clusters and wins over `include`. Both take exact cluster
names. A cluster with no endpoint adds no route.

- An `include` name that no project lists stops the apply and names the
  missing cluster, so a renamed or deleted cluster is noticed.
- A cluster whose endpoint is private, or fails any other safety rule below,
  stops the apply and names the destination and the reason. Add that cluster
  to `exclude`.
- The CLI's own messages are never shown, because they can carry addresses.
- The source is wired by the caller, because the CLI runs as a named user's
  login. Until the `wskit vpn` command wires it, a plan that uses
  `cloud-cluster` is refused.

```toml
"network.vpn.destination.gke.kind" = "cloud-cluster"
"network.vpn.destination.gke.targets" = "acme-prod"
"network.vpn.destination.gke.exclude" = "internal-tools"
"network.vpn.destination.gke.check_port" = "443"
```

## Safety rules

Every resolved address must pass all of these before any route changes. A
refusal names the destination and the reason, never the address.

- **Global unicast only.** Unspecified, loopback, private (RFC 1918 and IPv6
  unique local), link-local, shared address space (RFC 6598, which the mesh
  VPN uses), multicast, documentation, benchmarking and other reserved
  ranges are refused, as are the AS112 and AMT anycast blocks that the IANA
  special-purpose registries list. IPv6 must be in the global unicast
  block. An IPv4-mapped IPv6 address is checked as IPv4.
- **No overlap.** An address that falls inside any existing route other than
  the unit's own (connected subnets, the host's own addresses, mesh VPN
  routes, and other routes on the tunnel interface) or that is a default
  gateway is refused. A zero-length route counts as a default route.
- **Names, not addresses, in config.** A target that is an address, even
  with a trailing dot, in brackets or with a port, or a name whose last
  label is all digits, is refused.
- **Capped.** More routes than `max_routes` are refused. A change that adds
  and removes more than 16 routes in total needs a confirmation typed by the
  person; without one it is refused.
- **Dead-man first.** The unit arms the dead-man timer (ADR 0005 section 6)
  before it changes any route, and re-arms it after. If the timer cannot be
  armed, no route changes. If no timer is available, apply and revert are
  refused.
- **Only its own routes.** On Linux the unit tags its routes with routing
  protocol number 214 and lists only routes with that tag on the tunnel
  interface. macOS has no route tag, so the unit manages the static host
  routes on the tunnel interface. When it has no resolved record of its own
  and finds such routes there, apply and revert refuse and change nothing,
  so someone else's routes are never taken over or removed. Each apply
  changes only the difference.

## Files

| File | Linux | macOS | Mode |
|---|---|---|---|
| Resolved record (names and addresses, root only) | `/var/lib/agent-workstation-kit/vpn/resolved.json` | `/Library/Application Support/agent-workstation-kit/vpn/resolved.json` | `0600`, root |
| Published status (names and counts only) | `/var/lib/agent-workstation-kit/public/vpn-status.json` | `/Library/Application Support/agent-workstation-kit/public/vpn-status.json` | `0644`, root |

The resolved record carries a random salt that also goes into the route
state value, so the digests in receipts and events cannot be matched back to
an address. Routes found with no resolved record, such as those left by an
interrupted run, read as unsalted; the unit still reads, restores and
replaces them, and the next apply salts them again.

## Published status

Any local user, including a sandboxed agent, can read the status file
without `sudo`. It holds the schema name `wskit.vpn-status/1`, the state
(`up`, `degraded`, `down` or `unknown`), the update time, the provider, the
wanted and present route counts, and per destination its name, kind and
counts. It never holds an address. An `unknown` status carries no counts
and no destinations.

The writer and the reader enforce the same schema. The reader refuses
unknown fields, non-integer or out-of-range numbers, trailing data, a
symlink, a file not owned by root, and a file writable by group or others.
A missing file, or one older than 15 minutes, reads as `unknown`.

## Interruption stress run

`internal/units/vpn/stress_test.go` runs the revert as an engine
transaction in a child process and kills it at every boundary in turn, then
kills the recovering start at every boundary. After each kill the next start
must end at the previous receipt. The engine refuses a journal under a
folder that is not owned by root or the user, which breaks inside a sandbox
that maps root to another uid, so the run is opt-in. Run it in an ordinary
terminal:

```bash
WSKIT_VPN_STRESS=1 GOMAXPROCS=2 go test -count=1 -run 'TestStress' -v ./internal/units/vpn/
```

## Not built yet

- The `wskit vpn` command and its wiring to the engine and the conductor.
- Tunnel setup for each provider profile, the root-only gateway file, and
  the prompt that reads secrets on the controlling terminal.
- Running the GKE cluster list as a named user's login, and wiring it into
  the `wskit vpn` command; the read-only discovery audit.
- A periodic status refresh and the check-port probe; today the status is
  written at apply time and `up` means every route is present. Without a
  re-apply the status file reads as `unknown` after 15 minutes, and the
  unit's own status reports it as stale.
- Registering the `vpn.*` keys in `schema/profile.toml`.
- The dead-man timer itself, which ships with the `ssh` and `firewall`
  units (EPC-015). Until it exists, apply and revert are refused.
