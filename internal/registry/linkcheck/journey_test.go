package linkcheck

import (
	"context"
	"crypto/tls"
	"net/http"
	"sync"
	"testing"
)

// AC-6: over seven links with one moved, one broken, one refused, one unsafe
// redirect and one plain-http URL, the report lists exactly those and the
// rest as ok. The links go through the real client to a local TLS server;
// the test client dials that server for every host name and has the
// connection guard off, because the server is on loopback. Name resolution
// and the connection guard are therefore not exercised here; TestDialControl,
// TestNewClientRefusesLoopbackConnection and TestNewClientRefusesResolved
// cover the guard.
func TestJourneySevenLinks(t *testing.T) {
	t.Parallel()

	unsafeTarget := "https://" + ip4(10, 20, 30, 40) + "/admin"

	var mu sync.Mutex
	var seen []*http.Request
	mux := http.NewServeMux()
	mux.HandleFunc("/docs", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("/no-head", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/old", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/new", http.StatusMovedPermanently)
	})
	mux.HandleFunc("/new", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("/members", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) })
	mux.HandleFunc("/jump", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, unsafeTarget, http.StatusFound)
	})
	recorder := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r)
		mu.Unlock()
		mux.ServeHTTP(w, r)
	})
	srv, pool := tlsServer(t, recorder, tls.VersionTLS12, 0)

	client := newClient(clientConfig{rootCAs: pool, dialTo: srv.Listener.Addr().String(), unguarded: true})
	t.Cleanup(client.CloseIdleConnections)
	checker := New(client)
	checker.retryDelay = 0

	// The httptest certificate is valid for example.com.
	const site = "https://example.com"
	links := []Link{
		{ID: "g-plain", URL: "http://example.com/plain"},
		{ID: "c-moved", URL: site + "/old"},
		{ID: "f-unsafe", URL: site + "/jump"},
		{ID: "a-ok", URL: site + "/docs"},
		{ID: "e-refused", URL: site + "/members"},
		{ID: "b-ok-get", URL: site + "/no-head"},
		{ID: "d-broken", URL: site + "/missing"},
	}
	results, err := checker.Check(context.Background(), links)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}

	want := []struct {
		id         string
		status     Status
		httpStatus int
		newURL     string
		rule       Rule
	}{
		{"a-ok", StatusOK, 200, "", RuleNone},
		{"b-ok-get", StatusOK, 200, "", RuleNone},
		{"c-moved", StatusMoved, 200, site + "/new", RuleNone},
		{"d-broken", StatusBroken, 404, "", RuleNone},
		{"e-refused", StatusRefused, 403, "", RuleNone},
		{"f-unsafe", StatusBroken, 302, "", RulePrivate},
		{"g-plain", StatusInvalid, 0, "", RuleNone},
	}
	if len(results) != len(want) {
		t.Fatalf("got %d results, want %d: %+v", len(results), len(want), results)
	}
	for i, w := range want {
		got := results[i]
		if got.ID != w.id || got.Status != w.status || got.HTTPStatus != w.httpStatus || got.NewURL != w.newURL || got.Rule != w.rule {
			t.Errorf("result %d = %+v, want %s %s %d %q rule %q", i, got, w.id, w.status, w.httpStatus, w.newURL, w.rule)
		}
		if got.Reason == "" {
			t.Errorf("result %d (%s) has no reason", i, got.ID)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	for _, r := range seen {
		if r.Method != http.MethodHead && r.Method != http.MethodGet {
			t.Errorf("server saw %s %s", r.Method, r.URL)
		}
		if r.UserAgent() != UserAgent || r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
			t.Errorf("server saw %s %s with headers %v", r.Method, r.URL, r.Header)
		}
		if r.URL.Path == "/plain" || r.URL.Path == "/admin" {
			t.Errorf("server was asked for %s", r.URL.Path)
		}
	}
}
