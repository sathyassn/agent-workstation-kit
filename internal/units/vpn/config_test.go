package vpn

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

func pub4(last byte) netip.Addr { return a4(9, 9, 9, last) }

func pub6(last byte) netip.Addr {
	return netip.AddrFrom16([16]byte{0x26, 0x06, 0x47, 15: last})
}

func host(a netip.Addr) netip.Prefix { return netip.PrefixFrom(a, a.BitLen()) }

func priv4(last byte) netip.Addr { return a4(10, 1, 2, last) }

// names answers for DNS.
type names struct {
	addrs map[string][]netip.Addr
	srv   map[string][]string
}

var errNoName = errors.New("lookup failed on the server " + "x")

func (n names) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	if found, ok := n.addrs[strings.TrimSuffix(host, ".")]; ok {
		return found, nil
	}
	return nil, errNoName
}

func (n names) LookupSRV(_ context.Context, _, _, name string) (string, []*net.SRV, error) {
	hosts, ok := n.srv[name]
	if !ok {
		return "", nil, errNoName
	}
	var out []*net.SRV
	for _, h := range hosts {
		out = append(out, &net.SRV{Target: h + ".", Port: 1})
	}
	return "", out, nil
}

func options(hosts, srv string) map[contract.ConfigKey]string {
	return map[contract.ConfigKey]string{KeyProfile: ProfileIKEv2, KeyHosts: hosts, KeySRV: srv}
}

func TestOptions(t *testing.T) {
	t.Parallel()
	c, err := parseConfig(platform.Linux, options("DB.example.org., app.example.org,app.example.org", "_db._tcp.example.org"))
	if err != nil {
		t.Fatal(err)
	}
	data, err := encodeDestinations(c.destinations)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{
  "destinations": [
    {
      "name": "_db._tcp.example.org",
      "srv": true
    },
    {
      "name": "app.example.org"
    },
    {
      "name": "db.example.org"
    }
  ]
}
`
	if string(data) != want {
		t.Errorf("file =\n%s\nwant\n%s", data, want)
	}
	if back, err := decodeDestinations(string(data)); err != nil || len(back) != 3 || !back[0].SRV {
		t.Errorf("read back = %v, %v", back, err)
	}
}

func TestOptionsThatAreRefused(t *testing.T) {
	t.Parallel()
	address := pub4(7).String()
	for name, c := range map[string]struct {
		os   string
		in   map[contract.ConfigKey]string
		says string
	}{
		"no profile":        {platform.Linux, map[contract.ConfigKey]string{KeyHosts: "a.example.org"}, string(KeyProfile)},
		"no host":           {platform.Linux, options(" , ", ""), string(KeyHosts)},
		"an address":        {platform.Linux, options(address, ""), "looks like an address"},
		"an IPv6 address":   {platform.Linux, options(pub6(7).String(), ""), "looks like an address"},
		"a network":         {platform.Darwin, options("", address+"/24"), "looks like an address"},
		"a short address":   {platform.Linux, options("a.example.org,9", ""), "looks like an address"},
		"another line":      {platform.Linux, options("a.example.org\nb", ""), "not the name of a host"},
		"a very long label": {platform.Linux, options(strings.Repeat("a", 64)+".org", ""), "not the name of a host"},
		"a list too long": {platform.Linux, options(func() string {
			var all []string
			for i := range maxDestinations + 1 {
				all = append(all, "h"+strconv.Itoa(i)+".example.org")
			}
			return strings.Join(all, ",")
		}(), ""), "more than"},
	} {
		_, err := parseConfig(c.os, c.in)
		if !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: %v, want %q", name, err, c.says)
		} else if strings.Contains(err.Error(), address) {
			t.Errorf("%s: the error names the address", name)
		}
	}
	for _, text := range []string{"", "{}", `{"destinations":[{"name":"` + address + `"}]}`, `{"other":1}`} {
		if _, err := decodeDestinations(text); !errors.Is(err, ErrInvalidConfig) || strings.Contains(err.Error(), address) {
			t.Errorf("a damaged list = %v", err)
		}
	}
	// macOS has its own settings for the connection.
	if _, err := parseConfig(platform.Darwin, map[contract.ConfigKey]string{KeyHosts: "a.example.org"}); err != nil {
		t.Errorf("a Mac without a profile: %v", err)
	}
}

func TestLookUp(t *testing.T) {
	t.Parallel()
	r := names{
		addrs: map[string][]netip.Addr{"a.example.org": {pub4(1)}, "b.example.org": {pub4(2), pub6(2)}, "empty.example.org": {}},
		srv:   map[string][]string{"_db._tcp.example.org": {"a.example.org", "b.example.org"}, "_half._tcp.example.org": {"a.example.org", "gone.example.org"}, "_no._tcp.example.org": {}},
	}
	for name, c := range map[string]struct {
		d    Destination
		want int
	}{
		"a host":                       {Destination{Name: "b.example.org"}, 2},
		"a list of hosts":              {Destination{Name: "_db._tcp.example.org", SRV: true}, 3},
		"no such host":                 {Destination{Name: "gone.example.org"}, 0},
		"a host without an address":    {Destination{Name: "empty.example.org"}, 0},
		"a list with an unknown host":  {Destination{Name: "_half._tcp.example.org", SRV: true}, 0},
		"an empty list":                {Destination{Name: "_no._tcp.example.org", SRV: true}, 0},
		"a list that is not there yet": {Destination{Name: "_gone._tcp.example.org", SRV: true}, 0},
	} {
		got, err := lookUp(t.Context(), r, c.d)
		if len(got) != c.want || (c.want == 0) != errors.Is(err, ErrResolve) {
			t.Errorf("%s: %d addresses, %v", name, len(got), err)
		}
		if err != nil && strings.Contains(err.Error(), errNoName.Error()) {
			t.Errorf("%s: the error repeats the resolver: %v", name, err)
		}
	}
}
