package linkcheck

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
)

// tlsServer starts a local TLS test server and returns it with a pool that
// trusts its certificate.
func tlsServer(t *testing.T, h http.Handler, minTLS, maxTLS uint16) (*httptest.Server, *x509.CertPool) {
	t.Helper()

	srv := httptest.NewUnstartedServer(h)
	srv.TLS = &tls.Config{MinVersion: minTLS, MaxVersion: maxTLS} //nolint:gosec // a test server that offers old versions on purpose
	srv.StartTLS()
	t.Cleanup(srv.Close)

	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	return srv, pool
}

func get(t *testing.T, c *http.Client, u string) (*http.Response, error) {
	t.Helper()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, u, http.NoBody)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := c.Do(req)
	if err == nil {
		t.Cleanup(func() { _ = resp.Body.Close() })
	}
	return resp, err //nolint:wrapcheck // test helper
}

// AC-5: the client follows no redirect.
func TestClientFollowsNoRedirect(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	mux.HandleFunc("/from", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/to", http.StatusFound)
	})
	mux.HandleFunc("/to", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	srv, pool := tlsServer(t, mux, tls.VersionTLS12, 0)

	resp, err := get(t, newClient(clientConfig{rootCAs: pool, unguarded: true}), srv.URL+"/from")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/to" {
		t.Errorf("got %d to %q, want the 302 itself", resp.StatusCode, resp.Header.Get("Location"))
	}
}

// AC-5: the client keeps no cookies.
func TestClientKeepsNoCookies(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	mux.HandleFunc("/set", func(w http.ResponseWriter, _ *http.Request) {
		http.SetCookie(w, &http.Cookie{
			Name: "session", Value: "abc", Path: "/",
			Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode,
		})
		w.WriteHeader(http.StatusOK)
	})
	// /echo answers 409 when the request carries any cookie.
	mux.HandleFunc("/echo", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" {
			w.WriteHeader(http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	srv, pool := tlsServer(t, mux, tls.VersionTLS12, 0)

	c := newClient(clientConfig{rootCAs: pool, unguarded: true})
	if c.Jar != nil {
		t.Fatal("client has a cookie jar")
	}
	if _, err := get(t, c, srv.URL+"/set"); err != nil {
		t.Fatalf("GET /set: %v", err)
	}
	resp, err := get(t, c, srv.URL+"/echo")
	if err != nil {
		t.Fatalf("GET /echo: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("second request: status %d, want 200 (409 means it sent a cookie)", resp.StatusCode)
	}
}

// AC-5: the client refuses TLS below 1.2 and accepts 1.2.
func TestClientRefusesOldTLS(t *testing.T) {
	t.Parallel()

	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })

	old, oldPool := tlsServer(t, ok, tls.VersionTLS10, tls.VersionTLS11)
	if _, err := get(t, newClient(clientConfig{rootCAs: oldPool, unguarded: true}), old.URL); err == nil {
		t.Error("TLS 1.1 server: request succeeded, want a handshake failure")
	}
	// The same server answers a client that allows TLS 1.1, so the failure
	// above is the version floor and not a broken server.
	lax := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: oldPool, MinVersion: tls.VersionTLS10}}} //nolint:gosec // control client
	if _, err := get(t, lax, old.URL); err != nil {
		t.Fatalf("control client against the TLS 1.1 server: %v", err)
	}

	v12, v12Pool := tlsServer(t, ok, tls.VersionTLS12, tls.VersionTLS12)
	resp, err := get(t, newClient(clientConfig{rootCAs: v12Pool, unguarded: true}), v12.URL)
	if err != nil {
		t.Fatalf("TLS 1.2 server: %v", err)
	}
	if resp.TLS == nil || resp.TLS.Version != tls.VersionTLS12 {
		t.Errorf("TLS 1.2 server: negotiated %+v", resp.TLS)
	}

	tr, isTransport := underlyingTransport(NewClient().Transport)
	if !isTransport || tr.TLSClientConfig == nil || tr.TLSClientConfig.MinVersion != tls.VersionTLS12 {
		t.Error("NewClient's transport does not set TLS 1.2 as its floor")
	}
}

func underlyingTransport(rt http.RoundTripper) (*http.Transport, bool) {
	if ct, ok := rt.(*clientTransport); ok {
		return ct.base, ct.base != nil
	}
	tr, ok := rt.(*http.Transport)
	return tr, ok
}

// NewClient's own settings: no redirects, no jar, no proxy.
func TestNewClientSettings(t *testing.T) {
	t.Parallel()

	c := NewClient()
	if c.Jar != nil {
		t.Error("NewClient has a cookie jar")
	}
	if c.CheckRedirect == nil || !errors.Is(c.CheckRedirect(nil, nil), http.ErrUseLastResponse) {
		t.Error("NewClient follows redirects")
	}
	tr, ok := underlyingTransport(c.Transport)
	if !ok {
		t.Fatalf("transport is %T, want *http.Transport", c.Transport)
	}
	if tr.Proxy != nil {
		t.Error("NewClient uses a proxy")
	}
}

// The production client refuses to connect to a loopback address literal,
// in its plain form and in its IPv4-mapped IPv6 form. The URL names the
// address itself, so no name is resolved here; TestNewClientRefusesResolved
// covers a host name that resolves to a refused address.
func TestNewClientRefusesLoopbackConnection(t *testing.T) {
	t.Parallel()

	var reached atomic.Bool
	srv, _ := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached.Store(true)
		w.WriteHeader(http.StatusOK)
	}), tls.VersionTLS12, 0)
	listen := netip.MustParseAddrPort(srv.Listener.Addr().String())
	mapped := netip.AddrPortFrom(netip.AddrFrom16(listen.Addr().As16()), listen.Port())

	for _, u := range []string{srv.URL, "https://" + mapped.String()} {
		_, err := get(t, NewClient(), u)
		if !errors.Is(err, ErrUnsafeAddress) {
			t.Fatalf("%s: err = %v, want ErrUnsafeAddress", u, err)
		}
		var ue *UnsafeAddressError
		if !errors.As(err, &ue) || ue.Rule != RuleLoopback {
			t.Errorf("%s: err = %v, want rule loopback", u, err)
		}
	}
	if reached.Load() {
		t.Error("the request reached the server")
	}
}

// The connection guard applies every address rule.
func TestDialControl(t *testing.T) {
	t.Parallel()

	cases := []struct {
		addr string
		rule Rule
	}{
		{"127.0.0.1:443", RuleLoopback},
		{"[::1]:443", RuleLoopback},
		{"0.0.0.0:443", RuleUnspecified},
		{ip4(10, 0, 0, 1) + ":443", RulePrivate},
		{ip4(169, 254, 169, 254) + ":80", RuleLinkLocal},
		{ip4(100, 100, 100, 100) + ":443", RuleShared},
		{ip4(239, 1, 1, 1) + ":443", RuleMulticast},
		{ip6(0xfd, 0x12) + ":443", RulePrivate},
		{"[::ffff:" + ip4(10, 0, 0, 1) + "]:443", RulePrivate},
		{"[::ffff:" + ip4(169, 254, 169, 254) + "]:80", RuleLinkLocal},
		{ip4(192, 0, 2, 1) + ":443", RuleNone},
		{"[2001:db8::1]:443", RuleNone},
		{bracket(publicNAT64) + ":443", RuleNone},
		{bracket(publicLocalNAT64) + ":443", RuleNone},
	}
	for _, e := range embeddedCases {
		cases = append(cases, struct {
			addr string
			rule Rule
		}{bracket(e.addr) + ":443", e.rule})
	}
	for _, tc := range cases {
		err := dialControl("tcp", tc.addr, nil)
		if tc.rule == RuleNone {
			if err != nil {
				t.Errorf("%s: %v, want allowed", tc.addr, err)
			}
			continue
		}
		var ue *UnsafeAddressError
		if !errors.As(err, &ue) || ue.Rule != tc.rule {
			t.Errorf("%s: %v, want rule %s", tc.addr, err, tc.rule)
		}
		if want := netip.MustParseAddrPort(tc.addr).Addr(); ue != nil && ue.Addr != want {
			t.Errorf("%s: error names %s", tc.addr, ue.Addr)
		}
	}
	if err := dialControl("tcp", "not-an-address", nil); err == nil {
		t.Error("unparseable dial address allowed")
	}
}
