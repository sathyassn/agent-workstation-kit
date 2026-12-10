// Package firewall implements the firewall unit's mDNS controls (EPC-015 AC-11, TSK-038).
//
// It manages multicast DNS (5353/udp) as an explicit setting (`off`, `on`, or
// `on-interfaces`), defaulting to `off` on work machines. On Linux it manages
// UFW rules, /etc/avahi/avahi-daemon.conf, and avahi-daemon while keeping mDNS
// off every mesh-VPN interface. On macOS it manages Application Firewall
// (socketfilterfw) stealth mode and incoming Bonjour connections without
// touching pf, stating the platform gaps in plan output.
package firewall
