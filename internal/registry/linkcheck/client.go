package linkcheck

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"
)

// Transport limits of NewClient.
const (
	dialTimeout      = 10 * time.Second
	handshakeTimeout = 10 * time.Second
	idleTimeout      = 30 * time.Second
)

// clientConfig holds the test seams of newClient: a test trusts its own
// server's certificate, may dial that server whatever host the URL names,
// may turn off the connection guard to reach a loopback server, may resolve
// names through its own resolver, and may see (and stop) every connection
// the guard lets through.
type clientConfig struct {
	rootCAs   *x509.CertPool
	dialTo    string
	unguarded bool
	resolver  *net.Resolver
	// passed runs after the guard allows an address and before the
	// connection is made; an error stops the connection.
	passed func(address string) error
}

// NewClient returns the HTTP client for link checks. It follows no
// redirect (the checker follows them itself, after checking each target),
// keeps no cookies, uses no proxy, refuses TLS below 1.2, and refuses to
// connect to a loopback, private, link-local, shared, multicast or
// unspecified address, whatever host name led there.
func NewClient() *http.Client {
	return newClient(clientConfig{})
}

func newClient(cfg clientConfig) *http.Client {
	dialer := &net.Dialer{Timeout: dialTimeout, Resolver: cfg.resolver}
	if !cfg.unguarded {
		dialer.Control = dialControl
		if cfg.passed != nil {
			dialer.Control = func(network, address string, c syscall.RawConn) error {
				if err := dialControl(network, address, c); err != nil {
					return err
				}
				return cfg.passed(address)
			}
		}
	}
	dial := dialer.DialContext
	if cfg.dialTo != "" {
		dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, cfg.dialTo)
		}
	}
	transport := &http.Transport{
		Proxy:                  nil,
		DialContext:            dial,
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: cfg.rootCAs},
		TLSHandshakeTimeout:    handshakeTimeout,
		ResponseHeaderTimeout:  DefaultTimeout,
		MaxResponseHeaderBytes: MaxBodyBytes,
		MaxIdleConns:           MaxConcurrent,
		IdleConnTimeout:        idleTimeout,
		ForceAttemptHTTP2:      true,
	}
	return &http.Client{
		Transport: &clientTransport{base: transport},
		Jar:       nil,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// clientTransport wraps the underlying *http.Transport so the checker observes
// response status codes even when a wrapped *http.Client discards a redirect
// response whose Location header fails to parse before CheckRedirect runs.
type clientTransport struct {
	base *http.Transport
}

func (t *clientTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if resp != nil {
		recordObservedStatus(req.Context(), resp.StatusCode)
	}
	return resp, err //nolint:wrapcheck // thin RoundTripper wrapper
}

func (t *clientTransport) CloseIdleConnections() {
	t.base.CloseIdleConnections()
}

// dialControl refuses a connection to an address the address rules refuse.
// It runs after name resolution, on the address actually dialled.
func dialControl(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("parse dial address %q: %w", address, err)
	}
	if rule := addrRule(ap.Addr()); rule != RuleNone {
		return &UnsafeAddressError{Addr: ap.Addr(), Rule: rule}
	}
	return nil
}
