package firewall

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"

	"github.com/sathyassn/agent-workstation-kit/internal/guard"
)

// ErrNoLogin reports that nobody can say how the person who runs wskit is connected,
// such as in a terminal that goes on after its connection ended.
var ErrNoLogin = errors.New("nobody can say how you are connected to this machine")

// Login is how the person who runs wskit is connected now.
type Login struct {
	// Way is guard.Console at the machine itself. A login over another network than
	// the private one has an empty way.
	Way guard.Way
	// Local is the end of the connection on this machine. It is not valid at the
	// machine itself. Never print its address.
	Local netip.AddrPort
}

// network reports a login that comes over a network.
func (l Login) network() bool { return l.Way != guard.Console }

// noLogin is the reader until the safety timer offers one.
func noLogin(context.Context) (Login, error) { return Login{}, ErrNoLogin }

// interfaceOf finds the network interface of this machine that has address a.
func interfaceOf(a netip.Addr) (string, error) {
	cards, err := net.Interfaces()
	if err != nil {
		return "", fmt.Errorf("list the network interfaces: %w", err)
	}
	for _, card := range cards {
		addresses, err := card.Addrs()
		if err != nil {
			return "", fmt.Errorf("read the network interface %s: %w", card.Name, err)
		}
		for _, one := range addresses {
			prefix, ok := one.(*net.IPNet)
			if !ok {
				continue
			}
			if here, ok := netip.AddrFromSlice(prefix.IP); ok && here.Unmap() == a.Unmap().WithZone("") {
				return card.Name, nil
			}
		}
	}
	return "", nil
}
