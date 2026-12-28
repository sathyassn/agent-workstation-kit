package ssh

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// connection is one that the check asks sshd about. Never print its addresses.
type connection struct {
	from        string // for a person
	there, here netip.Addr
}

// connections are those that a Match can tell apart by where they come from: from the
// private network, from another network and from the machine itself. private says
// whether the private network is among them.
func (p *part) connections(ctx context.Context) (out []connection, private bool, err error) {
	loopback := netip.AddrFrom4([4]byte{127, 0, 0, 1})
	out = []connection{
		{from: "this machine itself", there: loopback, here: loopback},
		// Both addresses are for documentation, so they belong to nobody.
		{from: "another network", there: netip.MustParseAddr("203.0.113.9"), here: netip.MustParseAddr("203.0.113.7")},
	}
	network, err := p.o.PrivateNetwork(ctx)
	if ctx.Err() != nil {
		return nil, false, fmt.Errorf("ask about the private network: %w", ctx.Err())
	}
	if err != nil || !network.Up() {
		return out, false, nil // the detail of the check says so
	}
	mine, err := p.o.AddressesOf(network.Interface)
	if err != nil {
		return nil, false, err
	}
	for _, here := range mine {
		// The next address stands for another device there.
		out = append(out, connection{from: "the private network", there: here.Next(), here: here})
	}
	return out, len(mine) > 0, nil
}

// addressesOf are the addresses of this machine on a network interface, without those
// that count only on one link.
func addressesOf(name string) ([]netip.Addr, error) {
	card, err := net.InterfaceByName(name)
	if err != nil {
		return nil, fmt.Errorf("look for the network interface %s: %w", name, err)
	}
	addresses, err := card.Addrs()
	if err != nil {
		return nil, fmt.Errorf("read the network interface %s: %w", name, err)
	}
	var out []netip.Addr
	for _, one := range addresses {
		prefix, ok := one.(*net.IPNet)
		if !ok {
			continue
		}
		if addr, ok := netip.AddrFromSlice(prefix.IP); ok && !addr.Unmap().IsLinkLocalUnicast() {
			out = append(out, addr.Unmap())
		}
	}
	return out, nil
}

// check asks sshd what it would do with a connection of each account, because other
// files and their order count too. It asks about the agents as well, and about
// connections from several places. It also reads the files of others again, because no
// question finds a Match for an address that nobody asked about.
func (p *part) check(ctx context.Context) ([]contract.CheckResult, error) {
	in, found, err := p.unit.Remembered()
	if err != nil || !found {
		return nil, err //nolint:wrapcheck // managed names the part
	}
	c, err := parseConfig(p.o.OS, in)
	if err != nil {
		return nil, err
	}
	groups := p.groups(ctx)
	now, err := readSettings(p.o.Host, p.folder+mainFile, p.folder+ownFile)
	if err != nil {
		return nil, err
	}
	others := contract.CheckResult{Name: "other settings of sshd", OK: true, Detail: "none of them counts instead of those of the kit"}
	if blocked, _ := now.conflicts(c, groups); len(blocked) > 0 {
		others.OK, others.Detail = false, strings.Join(blocked, "; ")
	}
	out := []contract.CheckResult{others}
	places, private, err := p.connections(ctx)
	if err != nil {
		return nil, err
	}
	names := slices.Clone(c.users)
	if c.agent != "" {
		names = append(names, c.agent)
	}
	for _, name := range names {
		check := contract.CheckResult{Name: contract.CheckName("sshd for " + name), OK: true, Detail: "it lets " + name + " in only with a key"}
		if name == c.agent {
			check.Detail = "it does not let " + name + " in"
		}
		if !private {
			check.Partial = c.remoteAccess
			check.Detail += ". The private network is not up, so wskit did not ask about a connection from there"
		}
		for _, place := range places {
			answer, err := p.serverFor(ctx, name, place, c.port)
			if err != nil {
				return nil, err
			}
			if wrong := c.wrongIn(answer, name, groups); wrong != "" {
				check.OK, check.Detail = false, "for a connection from "+place.from+": "+wrong
				break
			}
		}
		out = append(out, check)
	}
	return out, nil
}

// serverFor is what sshd says about one connection. The question holds an address of
// the machine, so it does not run inside the transaction, which keeps every command.
func (p *part) serverFor(ctx context.Context, name string, from connection, port int) (string, error) {
	about := "user=" + name + ",host=" + from.there.String() + ",addr=" + from.there.String() + ",laddr=" + from.here.String() + ",lport=" + strconv.Itoa(port)
	answer, err := p.o.Host.Tool(ctx, p.ask("-T", "-C", about)...)
	if err != nil {
		return "", fmt.Errorf("ask the SSH server about %s: %w", name, err)
	}
	return answer, nil
}
