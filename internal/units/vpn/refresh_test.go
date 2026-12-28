package vpn

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// machine is a made-up Ubuntu with its routes and strongSwan.
type machine struct {
	host   platform.HostReader
	routes map[string]bool // those of the kit
	list   string          // the other routes, as ip writes them
	conns  string          // what swanctl says about the connection
	up     bool
	peer   netip.Addr // the gateway that the tunnel leads to
	sas    string     // instead of what swanctl says about the tunnel
	open   string     // the connections, as ss writes them
	clock  time.Time
	// refuse makes a command fail that has this word.
	refuse  string
	changes []string
	tries   int
}

func anotherConnection() string { return "other: IKEv2\n  remote: " + pub4(250).String() + "\n" }

func newMachine(t *testing.T, hosts ...string) *machine {
	t.Helper()
	m := &machine{
		routes: map[string]bool{}, peer: pub4(200), clock: time.Date(2026, 12, 24, 13, 0, 0, 0, time.UTC),
		list:  `[{"dst":"default","gateway":"` + priv4(1).String() + `","dev":"eth0","protocol":"dhcp"},{"dst":"` + a4(9, 9, 8, 0).String() + `/24","dev":"eth1"}]`,
		conns: anotherConnection() + Interface + ": IKEv2, no reauthentication\n  local:  %any\n  remote: " + pub4(200).String() + "\n  " + Interface + ": TUNNEL\n    remote: dynamic\n",
	}
	m.host = platform.HostReader{Root: t.TempDir(), Runner: m, CheckTool: func(string) error { return nil }}
	var all []Destination
	for _, h := range hosts {
		all = append(all, Destination{Name: h})
	}
	data, err := encodeDestinations(all)
	if err != nil {
		t.Fatal(err)
	}
	name := m.host.Path(destinationsFile)
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return m
}

func (m *machine) Run(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	line := strings.Join(spec.Argv, " ")
	if m.refuse != "" && strings.Contains(line, m.refuse) {
		return platform.ExecResult{ExitCode: 2, Stderr: "RTNETLINK " + pub4(1).String()}, nil
	}
	out := ""
	switch {
	case strings.Contains(line, "-6 route show"), strings.Contains(line, "--initiate"):
		if strings.Contains(line, "--initiate") {
			m.tries++
			m.up = true
		}
	case strings.Contains(line, "route show"):
		var found []json.RawMessage
		if err := json.Unmarshal([]byte(m.list), &found); err != nil {
			return platform.ExecResult{}, err
		}
		for to := range m.routes {
			found = append(found, json.RawMessage(`{"dst":"`+strings.TrimSuffix(to, "/32")+`","dev":"`+Interface+`","protocol":"`+routeProtocol+`"}`))
		}
		data, err := json.Marshal(found)
		if err != nil {
			return platform.ExecResult{}, err
		}
		out = string(data)
	case strings.Contains(line, " route "):
		verb, to := spec.Argv[3], spec.Argv[4]
		m.changes = append(m.changes, verb)
		if verb == "del" {
			delete(m.routes, to)
		} else {
			m.routes[to] = true
		}
	case strings.Contains(line, "--list-conns"):
		out = m.conns
	case strings.HasPrefix(line, "/usr/bin/ss "):
		out = m.open
	case strings.Contains(line, "--list-sas") && m.sas != "":
		out = m.sas
	case strings.Contains(line, "--list-sas") && m.up:
		out = Interface + ": #1, ESTABLISHED, IKEv2, 0a_i* 0b_r\n  local  'user @ lab' @ " + priv4(5).String() + "[4500] [" + priv4(6).String() + "]\n" +
			"  remote 'a @ gateway' @ " + m.peer.String() + "[4500]\n  AES_GCM_16-256\n  " + Interface + ": #1, reqid 1, INSTALLED, TUNNEL\n    remote " + a4(0, 0, 0, 0).String() + "/0\n"
	}
	return platform.ExecResult{Stdout: out}, nil
}

func (m *machine) now() time.Time { return m.clock }

func (m *machine) refresh(t *testing.T, r Resolver) (Status, error) {
	t.Helper()
	err := Job{Host: m.host, Resolver: r, Now: m.now}.Refresh(t.Context())
	s, readErr := readStatus(m.host)
	if readErr != nil || !s.Updated.Equal(m.now()) {
		t.Fatalf("the status = %+v, %v", s, readErr)
	}
	// Neither what a person reads nor the log of the system names an address.
	data, _ := os.ReadFile(m.host.Path(statusFile))
	text := string(data)
	if err != nil {
		text += err.Error()
	}
	for _, a := range []netip.Addr{pub4(1), priv4(1)} {
		if strings.Contains(text, strings.TrimSuffix(a.String(), "1")) {
			t.Errorf("an address is in %q", text)
		}
	}
	return s, err
}

func (m *machine) want(t *testing.T, when string, addrs ...netip.Addr) {
	t.Helper()
	var want, got []string
	for _, a := range addrs {
		want = append(want, host(a).String())
	}
	for to := range m.routes {
		got = append(got, to)
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("%s: routes = %q, want %q", when, got, want)
	}
}

func TestRefresh(t *testing.T) {
	t.Parallel()
	const a, b = "a.example.org", "b.example.org"
	m := newMachine(t, a, b)
	r := names{addrs: map[string][]netip.Addr{a: {pub4(1)}, b: {pub4(2), pub4(3)}}}
	s, err := m.refresh(t, r)
	if err != nil || !s.Tunnel || len(s.Destinations) != 2 || s.Destinations[1].Routes != 2 {
		t.Fatalf("refresh = %+v, %v", s, err)
	}
	m.want(t, "first", pub4(1), pub4(2), pub4(3))
	// The second time changes nothing.
	m.changes = nil
	if _, err := m.refresh(t, r); err != nil || len(m.changes) != 0 || m.tries != 1 {
		t.Errorf("the second refresh = %v, changes %q, tries %d", err, m.changes, m.tries)
	}
	// A name without an address keeps its routes, also for a long time.
	delete(r.addrs, b)
	for range 2 {
		s, err = m.refresh(t, r)
		if !errors.Is(err, ErrResolve) || s.Destinations[1].Problem == "" || !s.Tunnel {
			t.Errorf("a name without an address = %+v, %v", s, err)
		}
		m.want(t, "a name without an address", pub4(1), pub4(2), pub4(3))
		m.clock = m.clock.Add(oldAfter)
	}
	// Only root reads the addresses.
	if info, err := os.Stat(m.host.Path(routesFile)); err != nil || info.Mode().Perm() != rootOnly {
		t.Errorf("the list of routes = %v, %v", info, err)
	}
}

// DNS names another address. The old route stays as long as a program can still use the
// old address, and as long as the new route does not stand.
func TestRefreshKeepsAnOldRoute(t *testing.T) {
	t.Parallel()
	const name = "a.example.org"
	r := names{addrs: map[string][]netip.Addr{name: {pub4(1)}}}
	m := newMachine(t, name)
	step := func(when string, want error, later time.Duration, addrs ...netip.Addr) {
		t.Helper()
		m.clock = m.clock.Add(later)
		s, err := m.refresh(t, r)
		if !errors.Is(err, want) || (want == nil) != (s.Problem == "") {
			t.Errorf("%s: %+v, %v, want %v", when, s, err, want)
		}
		if want != nil && !strings.Contains(s.Problem, "stay") {
			t.Errorf("%s: it does not say that the old routes stay: %q", when, s.Problem)
		}
		m.want(t, when, addrs...)
	}
	step("the first time", nil, 0, pub4(1))
	r.addrs[name] = []netip.Addr{pub4(9)}
	m.refuse = " add "
	step("the system refuses the new route", ErrRoutes, 0, pub4(1))
	step("it refuses it for days", ErrRoutes, 3*oldAfter, pub4(1))
	m.refuse = ""
	m.open = "0 0 " + priv4(5).String() + ":50000 " + pub4(1).String() + ":443 users:((\"x\",pid=7,fd=3))\n"
	step("a connection is open", nil, 0, pub4(1), pub4(9))
	m.refuse = "/usr/bin/ss "
	step("nobody knows the connections", errInUse, 0, pub4(1), pub4(9))
	m.refuse, m.open = "", ""
	step("nobody uses it", nil, 0, pub4(9))
	r.addrs[name] = []netip.Addr{pub4(1)}
	step("DNS names the first one again", nil, 0, pub4(1), pub4(9))
	step("the next day is not over", nil, oldAfter-time.Minute, pub4(1), pub4(9))
	// The routes are there and the list is damaged: they count as seen now.
	if err := os.WriteFile(m.host.Path(routesFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	step("a damaged list", nil, time.Hour, pub4(1), pub4(9))
	step("a day after that", nil, oldAfter, pub4(1))
}

// The person takes a host out of the options.
func TestRefreshWithoutAHost(t *testing.T) {
	t.Parallel()
	const a, b = "a.example.org", "b.example.org"
	r := names{addrs: map[string][]netip.Addr{a: {pub4(1), pub4(2)}, b: {pub4(2), pub4(3)}}}
	m := newMachine(t, a, b)
	if _, err := m.refresh(t, r); err != nil {
		t.Fatal(err)
	}
	data, err := encodeDestinations([]Destination{{Name: a}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.host.Path(destinationsFile), data, 0o600); err != nil {
		t.Fatal(err)
	}
	m.refuse = " del "
	if s, err := m.refresh(t, r); !errors.Is(err, ErrRoutes) || s.Problem == "" {
		t.Errorf("a route that does not go = %+v, %v", s, err)
	}
	m.refuse = ""
	if _, err := m.refresh(t, r); err != nil {
		t.Error(err)
	}
	m.want(t, "without the host", pub4(1), pub4(2))
}

// The name of the gateway has another address than the tunnel that is open. A route to
// the open one would lead the tunnel into itself.
func TestRefreshKeepsTheTunnelOutOfItself(t *testing.T) {
	t.Parallel()
	const name = "a.example.org"
	r := names{addrs: map[string][]netip.Addr{name: {pub4(150), pub4(1)}}}
	for what, up := range map[string]bool{"a tunnel that is open": true, "a tunnel that the job starts": false} {
		m := newMachine(t, name)
		m.peer, m.up = pub4(150), up
		if s, err := m.refresh(t, r); !errors.Is(err, ErrRefusedAddress) || !s.Tunnel || s.Destinations[0].Problem == "" {
			t.Errorf("%s: %+v, %v", what, s, err)
		}
		m.want(t, what, pub4(1))
	}
	// A route from before leaves at once, also when the name has no address now.
	m := newMachine(t, name)
	m.peer, m.up = pub4(150), true
	m.routes[host(pub4(150)).String()], m.routes[host(pub4(7)).String()] = true, true
	if _, err := m.refresh(t, names{}); !errors.Is(err, ErrResolve) {
		t.Errorf("a route from before: %v", err)
	}
	m.want(t, "a route from before", pub4(7))
	// Without the address of the gateway nothing changes.
	for what, sas := range map[string]string{
		"no address":     Interface + ": #1, ESTABLISHED\n  remote 'x' @ %any[500]\n  " + Interface + ": #1, INSTALLED\n",
		"no remote line": Interface + ": #1, ESTABLISHED\n",
		"another form":   "  INSTALLED\n",
		"only one of two": Interface + ": #2, ESTABLISHED\n  remote 'x' @ " + pub4(150).String() + "[500]\n" +
			Interface + ": #1, DELETING\n",
	} {
		m := newMachine(t, name)
		m.sas = sas
		m.routes[host(pub4(7)).String()] = true
		if s, err := m.refresh(t, r); !errors.Is(err, ErrPeer) || s.Problem == "" || m.tries != 0 {
			t.Errorf("%s: %+v, %v, tries %d", what, s, err, m.tries)
		}
		m.want(t, what, pub4(7))
	}
}

func TestRefreshLeavesOutWhatMustNotGoThroughTheTunnel(t *testing.T) {
	t.Parallel()
	const name = "a.example.org"
	for what, bad := range map[string]netip.Addr{
		"a private address":      priv4(9),
		"the VPN gateway itself": pub4(200),
		"a network of its own":   a4(9, 9, 8, 7),
		"this machine":           a4(127, 0, 0, 1),
	} {
		m := newMachine(t, name)
		s, err := m.refresh(t, names{addrs: map[string][]netip.Addr{name: {bad, pub4(1)}}})
		if !errors.Is(err, ErrRefusedAddress) || s.Destinations[0].Problem == "" {
			t.Errorf("%s: %+v, %v", what, s, err)
		}
		m.want(t, what, pub4(1))
	}
}

// Without the gateway, or without the list of routes, no route changes.
func TestRefreshInDoubt(t *testing.T) {
	t.Parallel()
	const name = "a.example.org"
	r := names{addrs: map[string][]netip.Addr{name: {pub4(1)}}}
	for what, c := range map[string]struct {
		change func(*machine)
		want   error
	}{
		"no file of the person":       {func(m *machine) { m.conns = Interface + ": IKEv2\n  local:  %any\n  remote: %any\n" }, ErrNoGateway},
		"no connection":               {func(m *machine) { m.conns = anotherConnection() }, ErrNoGateway},
		"a gateway without a name":    {func(m *machine) { m.conns = Interface + ": IKEv2\n  remote: gone.example.org\n" }, ErrNoGateway},
		"strongSwan does not answer":  {func(m *machine) { m.refuse = "--list-conns" }, ErrNoGateway},
		"nothing about the tunnel":    {func(m *machine) { m.refuse = "--list-sas" }, ErrPeer},
		"no list of routes":           {func(m *machine) { m.refuse = "route show" }, ErrRoutes},
		"a list that nobody can read": {func(m *machine) { m.list = `[{"dst":"x"}]` }, ErrRoutes},
	} {
		m := newMachine(t, name)
		m.routes[host(pub4(7)).String()] = true
		c.change(m)
		s, err := m.refresh(t, r)
		if !errors.Is(err, c.want) || s.Problem == "" {
			t.Errorf("%s: %+v, %v, want %v", what, s, err, c.want)
		}
		if errors.Is(c.want, ErrNoGateway) && m.tries != 0 {
			t.Errorf("%s: it called the gateway", what)
		}
		m.want(t, what, pub4(7))
	}
	// A gateway that refuses does not take the routes away: without the tunnel the
	// system drops what goes to them.
	m := newMachine(t, name)
	m.refuse = "--initiate"
	s, err := m.refresh(t, r)
	if !errors.Is(err, ErrTunnel) || s.Tunnel || s.Destinations[0].Routes != 1 {
		t.Errorf("a gateway that refuses = %+v, %v", s, err)
	}
	m.want(t, "a gateway that refuses", pub4(1))
	// A route that the system refuses.
	m = newMachine(t, name)
	m.refuse = " add "
	if s, err := m.refresh(t, r); !errors.Is(err, ErrRoutes) || s.Problem == "" {
		t.Errorf("a refused route = %+v, %v", s, err)
	}
}

func TestRefreshAddsRouteWithoutReplacingConflict(t *testing.T) {
	t.Parallel()
	const name = "a.example.org"
	r := names{addrs: map[string][]netip.Addr{name: {pub4(1)}}}
	m := newMachine(t, name)
	if _, err := m.refresh(t, r); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if !slices.Equal(m.changes, []string{"add"}) {
		t.Fatalf("route verbs = %q, want [\"add\"] (must not use replace)", m.changes)
	}
	// If another route already exists when ip route add runs, report a conflict
	// and do not record or replace it.
	conflictHost := platform.HostReader{
		Root:      m.host.Root,
		Runner:    conflictRunner{base: m},
		CheckTool: func(string) error { return nil },
	}
	m.routes = map[string]bool{}
	m.changes = nil
	err := Job{Host: conflictHost, Resolver: r, Now: m.now}.Refresh(t.Context())
	if !errors.Is(err, ErrRoutes) || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("conflict refresh = %v, want ErrRoutes naming conflict", err)
	}
	if len(m.routes) != 0 {
		t.Fatalf("conflicting route was added to kit routes: %v", m.routes)
	}
}

type conflictRunner struct{ base *machine }

func (c conflictRunner) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	if strings.Contains(strings.Join(spec.Argv, " "), " route add ") {
		return platform.ExecResult{ExitCode: 2, Stderr: "RTNETLINK answers: File exists\n"}, nil
	}
	return c.base.Run(ctx, spec)
}

func TestRefreshFailsWhenTunnelDisappearsBeforePostConnectCheck(t *testing.T) {
	t.Parallel()
	const name = "a.example.org"
	r := names{addrs: map[string][]netip.Addr{name: {pub4(1)}}}
	m := newMachine(t, name)
	// Override --list-sas to stay empty even after --initiate succeeds, as for
	// a tunnel that disappears before the post-connect check.
	m.sas = " \n"
	s, err := m.refresh(t, r)
	if !errors.Is(err, ErrTunnel) {
		t.Fatalf("refresh when tunnel disappears = %+v, %v; want ErrTunnel", s, err)
	}
	if s.Tunnel {
		t.Fatalf("status.Tunnel = true when post-connect check saw no tunnel: %+v", s)
	}
}

func TestConnectionFiles(t *testing.T) {
	t.Parallel()
	for profile, words := range map[string][]string{
		ProfileIKEv2: {"version = 2", "auth = eap-mschapv2", "auth = pubkey"},
		ProfileIKEv1: {"version = 1", "local-1 {\n      auth = psk", "local-2 {\n      auth = xauth"},
	} {
		text := string(connection(profile))
		for _, word := range append(words, "if_id_in = "+interfaceID, "if_id_out = "+interfaceID) {
			if !strings.Contains(text, word) {
				t.Errorf("%s: no %q in\n%s", profile, word, text)
			}
		}
		if strings.Contains(text, "remote_addrs") || strings.Contains(text, "secret =") {
			t.Errorf("%s: the file of the kit names the gateway or a secret", profile)
		}
		for name, t2 := range map[string]string{"kit": text, "person": personStep(profile)} {
			if strings.Count(t2, "{") != strings.Count(t2, "}") {
				t.Errorf("%s, %s: the brackets do not match", profile, name)
			}
		}
	}
}

func TestThroughTunnel(t *testing.T) {
	t.Parallel()
	for answer, want := range map[string]bool{
		"   route to: x\n  interface: ipsec0\n": true,
		"  interface: ppp0\n":                   true,
		"  interface: en0\n":                    false,
		"":                                      false,
	} {
		if throughTunnel(answer) != want {
			t.Errorf("throughTunnel(%q) = %t", answer, !want)
		}
	}
}

// A host was added, and the job failed or was stopped before it wrote a status for
// the new list. The status of the earlier list does not count for it, so the check
// fails and names the job.
func TestCheckRefusesStatusOfOtherDestinations(t *testing.T) {
	t.Parallel()
	const a, b = "a.example.org", "b.example.org"
	m := newMachine(t, a)
	if _, err := m.refresh(t, names{addrs: map[string][]netip.Addr{a: {pub4(1)}}}); err != nil {
		t.Fatal(err)
	}
	s, err := readStatus(m.host)
	if err != nil {
		t.Fatal(err)
	}
	list := func(hosts ...string) []byte {
		t.Helper()
		var all []Destination
		for _, h := range hosts {
			all = append(all, Destination{Name: h})
		}
		data, err := encodeDestinations(all)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	if one, counts := tunnelCheck(s, list(a), m.now()); !one.OK || !counts {
		t.Errorf("the status of the same list = %+v, %t", one, counts)
	}
	one, counts := tunnelCheck(s, list(a, b), m.now())
	if one.OK || counts || !strings.Contains(one.Detail, "did not look at the hosts of the last apply") {
		t.Errorf("the status of an earlier list = %+v, %t", one, counts)
	}
	// A run that started after the result and wrote none, such as one that was
	// stopped, leaves no success that counts (A42).
	cut := s
	cut.Started = s.Updated.Add(time.Minute)
	if one, counts := tunnelCheck(cut, list(a), m.now()); one.OK || counts || !strings.Contains(one.Detail, "wrote no result") {
		t.Errorf("a run without its result = %+v, %t", one, counts)
	}
	cut.Started = time.Time{}
	if one, counts := tunnelCheck(cut, list(a), m.now()); one.OK || counts {
		t.Errorf("a status without its start = %+v, %t", one, counts)
	}
	// A status from before the digest says nothing about any list.
	s.For = ""
	if one, counts := tunnelCheck(s, list(a), m.now()); one.OK || counts {
		t.Errorf("a status without its list = %+v, %t", one, counts)
	}
}

// The job writes its start before anything else, so a run that is stopped before it
// ends leaves a status whose result is older than its start (A42).
func TestTheJobWritesItsStartFirst(t *testing.T) {
	t.Parallel()
	const a = "a.example.org"
	// The tunnel is down, so the job connects first and looks a second time, as on
	// every first connection.
	m := newMachine(t, a)
	s, err := m.refresh(t, names{addrs: map[string][]netip.Addr{a: {pub4(1)}}})
	if err != nil || m.tries != 1 {
		t.Fatalf("the first connection = %v after %d tries", err, m.tries)
	}
	if s.Started.IsZero() || s.Updated.Before(s.Started) {
		t.Errorf("a whole run: started %v, updated %v", s.Started, s.Updated)
	}
	// The fresh success counts.
	data, err := encodeDestinations([]Destination{{Name: a}})
	if err != nil {
		t.Fatal(err)
	}
	if one, counts := tunnelCheck(s, data, m.now()); !one.OK || !counts {
		t.Errorf("the check of a fresh success = %+v, %t", one, counts)
	}
}
