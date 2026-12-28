// Package vpn is the part for the office VPN: only the traffic to named hosts goes
// through the tunnel.
//
// On Ubuntu the part writes the connection for strongSwan, one tunnel interface and
// a job of the system. The approved plan and the record of the part hold names
// only. The job (Refresh) looks the names up, refuses every address that is not a
// public one, and sets the routes. When the interface goes, its routes go with it,
// so an undo needs no list of them. The gateway and the secrets are in a file that a
// person writes. The kit looks whether it is there and does not read it.
//
// On macOS a person adds the connection in System Settings. The part keeps the names
// and says for each whether its route goes through a tunnel.
//
// No error, note or status names an address. The job keeps the list of its routes in a
// file below /run that only root reads.
package vpn
