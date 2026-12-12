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
// and may turn off the connection guard to reach a loopback server.
type clientConfig struct {
	rootCAs   *x509.CertPool
	dialTo    string
	unguarded bool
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
	dialer := &net.Dialer{Timeout: dialTimeout}
	if !cfg.unguarded {
		dialer.Control = dialControl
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
		Transport: transport,
		Jar:       nil,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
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
