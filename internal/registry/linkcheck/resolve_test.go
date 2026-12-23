package linkcheck

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// DNS record types the fake resolver answers.
const (
	dnsTypeA    = 1
	dnsTypeAAAA = 28
)

// fakeDNS is a resolver double. It answers every A query with a and every
// AAAA query with aaaa, or with no record when that address is the zero
// Addr. It speaks DNS over an in-memory pipe, so no packet leaves the
// process, and it records each name it was asked for.
type fakeDNS struct {
	a, aaaa netip.Addr

	mu    sync.Mutex
	names []string
}

// resolver returns a Go resolver whose every server is this double.
func (f *fakeDNS) resolver() *net.Resolver {
	return &net.Resolver{
		PreferGo: true,
		Dial: func(context.Context, string, string) (net.Conn, error) {
			client, server := net.Pipe()
			go f.serve(server)
			return client, nil
		},
	}
}

func (f *fakeDNS) asked() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.names)
}

// serve answers queries on one connection. The connection is not a packet
// connection, so the Go resolver frames each message with a two-byte
// length.
func (f *fakeDNS) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	for {
		var size [2]byte
		if _, err := io.ReadFull(c, size[:]); err != nil {
			return
		}
		query := make([]byte, binary.BigEndian.Uint16(size[:]))
		if _, err := io.ReadFull(c, query); err != nil {
			return
		}
		resp := f.answer(query)
		if resp == nil {
			return
		}
		frame := binary.BigEndian.AppendUint16(nil, uint16(len(resp))) //nolint:gosec // a test answer is far below 64 KiB
		if _, err := c.Write(append(frame, resp...)); err != nil {
			return
		}
	}
}

// answer builds the response to one query, or nil for a malformed query.
func (f *fakeDNS) answer(query []byte) []byte {
	const header = 12
	if len(query) < header {
		return nil
	}
	// The question follows the header: a name as length-prefixed labels
	// ending in a zero byte, then a two-byte type and a two-byte class.
	i := header
	var labels []string
	for i < len(query) && query[i] != 0 {
		n := int(query[i])
		if i+1+n > len(query) {
			return nil
		}
		labels = append(labels, string(query[i+1:i+1+n]))
		i += 1 + n
	}
	end := i + 5
	if end > len(query) {
		return nil
	}
	qtype := binary.BigEndian.Uint16(query[i+1:])
	f.mu.Lock()
	f.names = append(f.names, strings.Join(labels, "."))
	f.mu.Unlock()

	var rdata []byte
	switch {
	case qtype == dnsTypeA && f.a.Is4():
		v := f.a.As4()
		rdata = v[:]
	case qtype == dnsTypeAAAA && f.aaaa.Is6():
		v := f.aaaa.As16()
		rdata = v[:]
	}
	answers := uint16(0)
	if rdata != nil {
		answers = 1
	}

	resp := append([]byte(nil), query[:2]...) // the query's ID
	resp = append(resp, 0x81, 0x80)           // a response; recursion desired and available; no error
	resp = binary.BigEndian.AppendUint16(resp, 1)
	resp = binary.BigEndian.AppendUint16(resp, answers)
	resp = append(resp, 0, 0, 0, 0) // no authority or additional records
	resp = append(resp, query[header:end]...)
	if rdata != nil {
		resp = append(resp, 0xc0, header) // the name: a pointer to the question's name
		resp = binary.BigEndian.AppendUint16(resp, qtype)
		resp = binary.BigEndian.AppendUint16(resp, 1) // class IN
		resp = binary.BigEndian.AppendUint32(resp, 60)
		resp = binary.BigEndian.AppendUint16(resp, uint16(len(rdata))) //nolint:gosec // 4 or 16
		resp = append(resp, rdata...)
	}
	return resp
}

// countingListener counts the connections it accepts.
type countingListener struct {
	net.Listener

	accepted *atomic.Int32
}

func (l countingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.accepted.Add(1)
	}
	return c, err //nolint:wrapcheck // passes the listener's own error through
}

// errStopped is what the test's after-guard hook returns to stop a
// connection the guard allowed, so that no test connects to a remote
// address.
var errStopped = errors.New("test stopped the connection after the guard")

// A host name that resolves to a refused address is refused when the
// connection is made: NewClient's guard checks the resolved address, the
// result is broken with that address's rule, and the listener behind the
// name accepts no connection.
func TestNewClientRefusesResolved(t *testing.T) {
	t.Parallel()

	var accepted atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	srv.Listener = countingListener{Listener: srv.Listener, accepted: &accepted}
	srv.TLS = &tls.Config{MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	listen := netip.MustParseAddrPort(srv.Listener.Addr().String())
	const host = "docs.example.com"
	link := "https://" + host + ":" + strconv.Itoa(int(listen.Port())) + "/x"

	cases := []struct {
		name    string
		a, aaaa netip.Addr
		rule    Rule
	}{
		{name: "A loopback, where the listener is", a: listen.Addr(), rule: RuleLoopback},
		{name: "A private", a: netip.AddrFrom4([4]byte{10, 0, 0, 1}), rule: RulePrivate},
		{name: "A link-local", a: netip.AddrFrom4([4]byte{169, 254, 169, 254}), rule: RuleLinkLocal},
		{name: "AAAA IPv4-mapped private", aaaa: netip.AddrFrom16(netip.AddrFrom4([4]byte{10, 0, 0, 1}).As16()), rule: RulePrivate},
		{name: "AAAA unique local", aaaa: netip.AddrFrom16([16]byte{0xfd, 0x12, 15: 1}), rule: RulePrivate},
		{name: "AAAA NAT64 carrying link-local", aaaa: embed(pfxNAT64, at96, [4]byte{169, 254, 169, 254}), rule: RuleLinkLocal},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dns := &fakeDNS{a: tc.a, aaaa: tc.aaaa}
			var mu sync.Mutex
			var passed []string
			client := newClient(clientConfig{
				resolver: dns.resolver(),
				// A connection the guard allows is recorded. It reaches
				// the local listener only, never a remote address.
				passed: func(address string) error {
					mu.Lock()
					passed = append(passed, address)
					mu.Unlock()
					if address == listen.String() {
						return nil
					}
					return errStopped
				},
			})
			t.Cleanup(client.CloseIdleConnections)
			checker := New(client)
			checker.retryDelay, checker.timeout = 0, 5*time.Second

			got := checkOne(t, checker, link)
			if got.Status != StatusBroken || got.Rule != tc.rule {
				t.Errorf("got %q rule %q, want broken rule %q (reason %q)", got.Status, got.Rule, tc.rule, got.Reason)
			}
			if !strings.Contains(got.Reason, string(tc.rule)) {
				t.Errorf("reason %q does not name rule %q", got.Reason, tc.rule)
			}
			if !strings.Contains(got.Reason, reasonRefusedAddress) {
				t.Errorf("reason %q does not mention %q", got.Reason, reasonRefusedAddress)
			}
			for _, addr := range []netip.Addr{tc.a, tc.aaaa} {
				if !addr.IsValid() {
					continue
				}
				for _, form := range []string{addr.String(), addr.Unmap().String()} {
					if strings.Contains(got.Reason, form) {
						t.Errorf("reason %q leaked refused address %s", got.Reason, form)
					}
				}
			}
			if !slices.Contains(dns.asked(), host) {
				t.Errorf("the resolver was asked for %v, not %s", dns.asked(), host)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(passed) != 0 {
				t.Errorf("the guard allowed %v", passed)
			}
		})
	}
	// The parallel subtests finish before this cleanup runs.
	t.Cleanup(func() {
		if n := accepted.Load(); n != 0 {
			t.Errorf("the listener accepted %d connections, want none", n)
		}
	})
}

// The same harness lets a public resolved address through the guard, so the
// refusals above come from the address rules and not from the harness.
func TestNewClientAllowsResolvedPublic(t *testing.T) {
	t.Parallel()

	public := netip.AddrFrom4([4]byte{192, 0, 2, 10})
	dns := &fakeDNS{a: public}
	var passed atomic.Value
	client := newClient(clientConfig{
		resolver: dns.resolver(),
		passed: func(address string) error {
			passed.Store(address)
			return errStopped
		},
	})
	checker := New(client)
	checker.retryDelay, checker.timeout = 0, 5*time.Second

	got := checkOne(t, checker, "https://docs.example.com/x")
	if got.Status != StatusBroken || got.Rule != RuleNone || !strings.Contains(got.Reason, reasonTransportError) {
		t.Errorf("got %q rule %q reason %q, want broken with %q", got.Status, got.Rule, got.Reason, reasonTransportError)
	}
	if strings.Contains(got.Reason, errStopped.Error()) {
		t.Errorf("reason %q leaked raw unclassified error text", got.Reason)
	}
	if want := netip.AddrPortFrom(public, 443).String(); passed.Load() != want {
		t.Errorf("the guard allowed %v, want %s", passed.Load(), want)
	}
}

// hostSplitTransport routes the first hop to the local test server client and
// every other host to the guarded production client, so a real redirect to a
// host resolving to a refused IP exercises client.go's dialControl end to end.
type hostSplitTransport struct {
	localHost string
	local     http.RoundTripper
	guarded   http.RoundTripper
}

func (t *hostSplitTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Hostname() == t.localHost {
		return t.local.RoundTrip(req)
	}
	return t.guarded.RoundTrip(req)
}

// A redirect to a host name that resolves to a refused IP hits dialControl and
// returns UnsafeAddressError; Result.Reason must name the refusal rule while
// omitting the refused IP, host, and path.
func TestNewClientRefusesResolvedAfterRedirect(t *testing.T) {
	t.Parallel()

	const (
		secretHost = "private-target.example.org"
		secretPath = "/internal-secret-path"
	)

	cases := []struct {
		name           string
		redirectStatus int
		a, aaaa        netip.Addr
		rule           Rule
	}{
		{
			name:           "302 redirect resolving to private IPv4",
			redirectStatus: http.StatusFound,
			a:              netip.AddrFrom4([4]byte{10, 20, 30, 40}),
			rule:           RulePrivate,
		},
		{
			name:           "301 redirect resolving to link-local IPv4",
			redirectStatus: http.StatusMovedPermanently,
			a:              netip.AddrFrom4([4]byte{169, 254, 169, 254}),
			rule:           RuleLinkLocal,
		},
		{
			name:           "302 redirect resolving to unique-local IPv6",
			redirectStatus: http.StatusFound,
			aaaa:           netip.AddrFrom16([16]byte{0xfd, 0x12, 15: 9}),
			rule:           RulePrivate,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			mux := http.NewServeMux()
			mux.HandleFunc("/start", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", "https://"+secretHost+secretPath)
				w.WriteHeader(tc.redirectStatus)
			})
			srv, pool := tlsServer(t, mux, tls.VersionTLS12, 0)

			localClient := newClient(clientConfig{
				rootCAs:   pool,
				dialTo:    srv.Listener.Addr().String(),
				unguarded: true,
			})
			t.Cleanup(localClient.CloseIdleConnections)

			dns := &fakeDNS{a: tc.a, aaaa: tc.aaaa}
			guardedClient := newClient(clientConfig{
				resolver: dns.resolver(),
				passed: func(string) error {
					return errStopped
				},
			})
			t.Cleanup(guardedClient.CloseIdleConnections)

			splitClient := &http.Client{
				Transport: &hostSplitTransport{
					localHost: "example.com",
					local:     localClient.Transport,
					guarded:   guardedClient.Transport,
				},
				CheckRedirect: func(*http.Request, []*http.Request) error {
					return http.ErrUseLastResponse
				},
			}
			checker := New(splitClient)
			checker.retryDelay, checker.timeout = 0, 5*time.Second

			got := checkOne(t, checker, "https://example.com/start")
			if got.Status != StatusBroken || got.Rule != tc.rule {
				t.Fatalf("got %q rule %q, want broken rule %q (reason %q)", got.Status, got.Rule, tc.rule, got.Reason)
			}
			if got.HTTPStatus != tc.redirectStatus {
				t.Errorf("HTTPStatus = %d, want %d", got.HTTPStatus, tc.redirectStatus)
			}
			if got.NewURL != "" {
				t.Errorf("NewURL = %q, want empty", got.NewURL)
			}
			if !strings.Contains(got.Reason, string(tc.rule)) {
				t.Errorf("reason %q does not name rule %q", got.Reason, tc.rule)
			}
			if !strings.Contains(got.Reason, reasonRefusedAddress) {
				t.Errorf("reason %q does not mention %q", got.Reason, reasonRefusedAddress)
			}
			if !slices.Contains(dns.asked(), secretHost) {
				t.Errorf("resolver was asked for %v, not %s", dns.asked(), secretHost)
			}
			for _, addr := range []netip.Addr{tc.a, tc.aaaa} {
				if !addr.IsValid() {
					continue
				}
				for _, form := range []string{addr.String(), addr.Unmap().String()} {
					if strings.Contains(got.Reason, form) {
						t.Errorf("reason %q leaked refused address %s after redirect", got.Reason, form)
					}
				}
			}
			for _, leaked := range []string{secretHost, secretPath} {
				if strings.Contains(got.Reason, leaked) {
					t.Errorf("reason %q leaked %q after redirect", got.Reason, leaked)
				}
			}
		})
	}
}
