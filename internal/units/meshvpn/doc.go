// Package meshvpn implements the mesh VPN setup unit (EPC-016,
// contract.UnitMeshVPN, root scope on Linux and macOS).
//
// It manages the Tailscale daemon, writes the kit-owned mesh-vpn config
// record, emits an explicit operator hand-over for interactive tailnet sign-in
// (never storing or passing auth keys), and verifies connected tailnet, tags,
// and mesh address state.
package meshvpn
