// Package remotedesktop lets a remote desktop be reached only over the private network.
//
// The remote desktop is a NoMachine server that a person installed and holds a licence
// for. The kit buys, downloads and activates nothing. Without a server the part says that
// it is not set up. With one it needs the firewall first, opens the port of the server on
// the private network, and turns off what the server opens or announces by itself.
//
// The change runs under the safety timer, and package managed makes the preview, the
// apply and the undo.
package remotedesktop
