// Package meshvpn turns on the service of the private network, Tailscale, and says
// how the network is. A person installs the program and signs in. The package never
// signs in or out, and changes no account, device name or access rule.
//
// Nothing here returns or prints an address, a name or an ID of the network. What
// the program says is read only for the fields in network.go.
package meshvpn
