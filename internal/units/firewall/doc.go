// Package firewall implements the "firewall" root-scope unit (EPC-015 Unit 1,
// TSK-038): configures Linux UFW (default-deny inbound, mesh-VPN SSH allow,
// explicit mDNS policy) and Avahi (publish-workstation=no, mesh-VPN excluded),
// or macOS Application Firewall (socketfilterfw stealth mode and Bonjour
// incoming policy, never touching pf), under the EPC-015 dead-man timer,
// console-only confirmation, mesh-VPN preservation, and backup-verified revert.
package firewall
