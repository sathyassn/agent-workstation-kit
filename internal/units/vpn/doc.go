// Package vpn is the generic split-tunnel VPN unit (EPC-007, ADR 0005
// sections 2d and 10c). One unit serves every fleet: the fleet supplies a
// provider profile, the tunnel interface name and typed destinations, all
// as names. Addresses never appear in tracked config, plans, events, errors
// or the published status file.
//
// Plan is read-only and needs no network: it validates the config and lists
// the targets. Apply resolves each destination through its typed source,
// refuses any address that is not global unicast or that overlaps a local
// route or the default gateway, caps the route count, arms the dead-man
// timer, and only then changes routes through the vpn-routes state
// provider. Revert arms the timer the same way and removes every route and
// file the unit owns; a repeated or resumed revert is a no-op.
package vpn
