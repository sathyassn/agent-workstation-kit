// Package firewall closes a machine to every network except the private one.
//
// On Ubuntu that is UFW: first the rule for the connection in use, then the policy,
// and turning on comes last. It also decides whether the machine answers when others
// look for devices in the local network (mDNS). On a Mac it is the application
// firewall, which decides for each program and knows no networks.
//
// Rules that a person made stay. The change runs under the safety timer, and package
// managed makes the preview, the apply and the undo.
package firewall
