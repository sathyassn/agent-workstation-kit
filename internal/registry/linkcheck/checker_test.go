package linkcheck

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// reply is one scripted answer of the fake doer.
type reply struct {
	status   int
	location string
	body     io.ReadCloser
	err      error
	// block makes the doer wait until the request's context ends.
	block bool
}

// fakeDoer answers requests from a script keyed by "METHOD URL". Each key's
// replies are used in order and the last one repeats. A request with no
// script gets 404.
type fakeDoer struct {
	mu      sync.Mutex
	script  map[string][]reply
	used    map[string]int
	reqs    []*http.Request
	onEnter func()
	onLeave func()
}

func newFake(script map[string][]reply) *fakeDoer {
	return &fakeDoer{script: script, used: map[string]int{}}
}

func (f *fakeDoer) Do(req *http.Request) (*http.Response, error) {
	if f.onEnter != nil {
		f.onEnter()
	}
	if f.onLeave != nil {
		defer f.onLeave()
	}
	key := req.Method + " " + req.URL.String()
	f.mu.Lock()
	f.reqs = append(f.reqs, req)
	replies := f.script[key]
	n := f.used[key]
	f.used[key] = n + 1
	f.mu.Unlock()

	r := reply{status: http.StatusNotFound}
	if len(replies) > 0 {
		r = replies[min(n, len(replies)-1)]
	}
	if r.block {
		<-req.Context().Done()
		return nil, req.Context().Err()
	}
	if r.err != nil {
		return nil, r.err
	}
	header := http.Header{}
	if r.location != "" {
		header.Set("Location", r.location)
	}
	body := r.body
	if body == nil {
		body = io.NopCloser(strings.NewReader(""))
	}
	return &http.Response{StatusCode: r.status, Header: header, Body: body, Request: req}, nil
}

func (f *fakeDoer) requests() []*http.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*http.Request(nil), f.reqs...)
}

func (f *fakeDoer) count(method, u string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.used[method+" "+u]
}

// testChecker returns a checker with no retry wait. No test waits for its
// timeout to end.
func testChecker(d Doer) *Checker {
	c := New(d)
	c.retryDelay = 0
	c.timeout = time.Minute
	return c
}

func checkOne(t *testing.T, c *Checker, u string) Result {
	t.Helper()

	results, err := c.Check(context.Background(), []Link{{ID: "link", URL: u}})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("Check returned %d results, want 1", len(results))
	}
	return results[0]
}

// ip4 and ip6 build addresses at run time so that the source holds no
// address literal outside the documentation ranges.
func ip4(a, b, c, d byte) string { return netip.AddrFrom4([4]byte{a, b, c, d}).String() }

// ip6 gives the bracketed host of the address hi:lo::1.
func ip6(hi, lo byte) string {
	var b [16]byte
	b[0], b[1], b[15] = hi, lo, 1
	return "[" + netip.AddrFrom16(b).String() + "]"
}

// embed gives the IPv6 address that starts with prefix and carries v4 at the
// byte offsets at.
func embed(prefix []byte, at [4]int, v4 [4]byte) netip.Addr {
	var b [16]byte
	copy(b[:], prefix)
	for i, o := range at {
		b[o] = v4[i]
	}
	return netip.AddrFrom16(b)
}

// bracket gives the URL host of an address.
func bracket(a netip.Addr) string { return "[" + a.String() + "]" }

// Prefixes and IPv4 offsets of the IPv6 forms that carry an IPv4 address.
var (
	pfxNAT64      = []byte{0x00, 0x64, 0xff, 0x9b}
	pfxNAT64Local = []byte{0x00, 0x64, 0xff, 0x9b, 0x00, 0x01}
	pfx6to4       = []byte{0x20, 0x02}
	// pfxTeredo names a documentation-range server, 192.0.2.1.
	pfxTeredo     = []byte{0x20, 0x01, 0x00, 0x00, 192, 0, 2, 1}
	pfxTranslated = []byte{8: 0xff, 9: 0xff}
	at96          = [4]int{12, 13, 14, 15}
	at48          = [4]int{6, 7, 9, 10}
	at56          = [4]int{7, 9, 10, 11}
	at64          = [4]int{9, 10, 11, 12}
	at6to4        = [4]int{2, 3, 4, 5}
	atTeredo      = [4]int{4, 5, 6, 7}
)

// inverted gives an IPv4 address with every bit flipped, as Teredo stores
// its client address.
func inverted(v4 [4]byte) [4]byte { return [4]byte{^v4[0], ^v4[1], ^v4[2], ^v4[3]} }

// embeddedCases are IPv6 addresses that carry a refused IPv4 address, each
// with the rule that refuses it.
var embeddedCases = []struct {
	name string
	addr netip.Addr
	rule Rule
}{
	{"NAT64 carrying link-local", embed(pfxNAT64, at96, [4]byte{169, 254, 169, 254}), RuleLinkLocal},
	{"NAT64 carrying loopback", embed(pfxNAT64, at96, [4]byte{127, 0, 0, 1}), RuleLoopback},
	{"NAT64 carrying private", embed(pfxNAT64, at96, [4]byte{10, 0, 0, 1}), RulePrivate},
	{"NAT64 carrying shared", embed(pfxNAT64, at96, [4]byte{100, 64, 0, 1}), RuleShared},
	{"local NAT64 /48 carrying link-local", embed(pfxNAT64Local, at48, [4]byte{169, 254, 169, 254}), RuleLinkLocal},
	{"local NAT64 /56 carrying private", embed(pfxNAT64Local, at56, [4]byte{192, 168, 1, 1}), RulePrivate},
	{"local NAT64 /64 carrying loopback", embed(pfxNAT64Local, at64, [4]byte{127, 0, 0, 1}), RuleLoopback},
	{"local NAT64 /64 carrying link-local", embed(pfxNAT64Local, at64, [4]byte{169, 254, 169, 254}), RuleLinkLocal},
	{"local NAT64 /96 carrying link-local", embed(pfxNAT64Local, at96, [4]byte{169, 254, 169, 254}), RuleLinkLocal},
	{"local NAT64 /96 carrying shared", embed(pfxNAT64Local, at96, [4]byte{100, 100, 0, 1}), RuleShared},
	{"6to4 carrying link-local", embed(pfx6to4, at6to4, [4]byte{169, 254, 169, 254}), RuleLinkLocal},
	{"6to4 carrying private", embed(pfx6to4, at6to4, [4]byte{172, 16, 0, 1}), RulePrivate},
	{"Teredo server private", embed(pfxTeredo[:4], atTeredo, [4]byte{10, 1, 1, 1}), RulePrivate},
	{"Teredo client loopback", embed(pfxTeredo, at96, inverted([4]byte{127, 0, 0, 1})), RuleLoopback},
	{"IPv4-translated carrying link-local", embed(pfxTranslated, at96, [4]byte{169, 254, 169, 254}), RuleLinkLocal},
	{"IPv4-compatible carrying private", embed(nil, at96, [4]byte{10, 0, 0, 1}), RulePrivate},
}

// publicNAT64 carries a documentation-range address, 192.0.2.10; it stays
// allowed so that an IPv6-only host can still check a public site.
var publicNAT64 = embed(pfxNAT64, at96, [4]byte{192, 0, 2, 10})

// publicLocalNAT64 carries the documentation-range address 198.51.100.100
// in the local-use /48 layout. The longer layouts would read prefix and
// address bytes as shared space; they are not valid encodings of it, so it
// stays allowed.
var publicLocalNAT64 = embed(pfxNAT64Local, at48, [4]byte{198, 51, 100, 100})

const base = "https://docs.example.com"

// withUser is a URL that carries user information, built so that the source
// holds nothing that reads as an email address.
var withUser = (&url.URL{Scheme: "https", User: url.User("user"), Host: "docs.example.com", Path: "/x"}).String()

// AC-1: each link gets exactly one verdict, with the HTTP status and a reason.
func TestCheckVerdicts(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		url        string
		script     map[string][]reply
		status     Status
		httpStatus int
		newURL     string
		reason     string
	}{
		{
			name:   "ok",
			url:    base + "/ok",
			script: map[string][]reply{"HEAD " + base + "/ok": {{status: 200}}},
			status: StatusOK, httpStatus: 200, reason: "200",
		},
		{
			name:   "ok after HEAD 405 and GET",
			url:    base + "/no-head",
			script: map[string][]reply{"HEAD " + base + "/no-head": {{status: 405}}, "GET " + base + "/no-head": {{status: 200}}},
			status: StatusOK, httpStatus: 200, reason: "200",
		},
		{
			name:   "ok after HEAD 501 and GET",
			url:    base + "/no-head",
			script: map[string][]reply{"HEAD " + base + "/no-head": {{status: 501}}, "GET " + base + "/no-head": {{status: 204}}},
			status: StatusOK, httpStatus: 204, reason: "204",
		},
		{
			name: "moved by 301",
			url:  base + "/old",
			script: map[string][]reply{
				"HEAD " + base + "/old": {{status: 301, location: base + "/new"}},
				"HEAD " + base + "/new": {{status: 200}},
			},
			status: StatusMoved, httpStatus: 200, newURL: base + "/new", reason: "301",
		},
		{
			name: "moved by 308 with a relative location",
			url:  base + "/old",
			script: map[string][]reply{
				"HEAD " + base + "/old": {{status: 308, location: "/new"}},
				"HEAD " + base + "/new": {{status: 200}},
			},
			status: StatusMoved, httpStatus: 200, newURL: base + "/new", reason: "308",
		},
		{
			name: "two permanent redirects give the last target",
			url:  base + "/a",
			script: map[string][]reply{
				"HEAD " + base + "/a": {{status: 301, location: base + "/b"}},
				"HEAD " + base + "/b": {{status: 308, location: base + "/c"}},
				"HEAD " + base + "/c": {{status: 200}},
			},
			status: StatusMoved, httpStatus: 200, newURL: base + "/c", reason: "301",
		},
		{
			name: "temporary redirect is followed and stays ok",
			url:  base + "/latest",
			script: map[string][]reply{
				"HEAD " + base + "/latest": {{status: 302, location: base + "/v2"}},
				"HEAD " + base + "/v2":     {{status: 200}},
			},
			status: StatusOK, httpStatus: 200, reason: "302",
		},
		{
			name: "permanent redirect behind a temporary one leaves the link ok",
			url:  base + "/latest",
			script: map[string][]reply{
				"HEAD " + base + "/latest": {{status: 307, location: base + "/v2"}},
				"HEAD " + base + "/v2":     {{status: 301, location: base + "/v3"}},
				"HEAD " + base + "/v3":     {{status: 200}},
			},
			status: StatusOK, httpStatus: 200, reason: "307",
		},
		{
			name: "moved to a broken page is broken",
			url:  base + "/old",
			script: map[string][]reply{
				"HEAD " + base + "/old":  {{status: 301, location: base + "/gone"}},
				"HEAD " + base + "/gone": {{status: 404}},
			},
			status: StatusBroken, httpStatus: 404, reason: "404",
		},
		{
			name:   "redirect without a location",
			url:    base + "/r",
			script: map[string][]reply{"HEAD " + base + "/r": {{status: 302}}},
			status: StatusBroken, httpStatus: 302, reason: "Location",
		},
		{
			name:   "not found",
			url:    base + "/missing",
			script: map[string][]reply{"HEAD " + base + "/missing": {{status: 404}}},
			status: StatusBroken, httpStatus: 404, reason: "404",
		},
		{
			name:   "gone",
			url:    base + "/gone",
			script: map[string][]reply{"HEAD " + base + "/gone": {{status: 410}}},
			status: StatusBroken, httpStatus: 410, reason: "410",
		},
		{
			name:   "server error after the retry",
			url:    base + "/down",
			script: map[string][]reply{"HEAD " + base + "/down": {{status: 503}}},
			status: StatusBroken, httpStatus: 503, reason: "503",
		},
		{
			name:   "transport error",
			url:    base + "/x",
			script: map[string][]reply{"HEAD " + base + "/x": {{err: errors.New("connection reset")}}},
			status: StatusBroken, httpStatus: 0, reason: "connection reset",
		},
		{
			name:   "forbidden",
			url:    base + "/f",
			script: map[string][]reply{"HEAD " + base + "/f": {{status: 403}}},
			status: StatusRefused, httpStatus: 403, reason: "403",
		},
		{
			name:   "unauthorised",
			url:    base + "/u",
			script: map[string][]reply{"HEAD " + base + "/u": {{status: 401}}},
			status: StatusRefused, httpStatus: 401, reason: "401",
		},
		{
			name:   "rate limited after the retry",
			url:    base + "/busy",
			script: map[string][]reply{"HEAD " + base + "/busy": {{status: 429}}},
			status: StatusRefused, httpStatus: 429, reason: "429",
		},
		{
			name:   "non-standard bot refusal",
			url:    base + "/bot",
			script: map[string][]reply{"HEAD " + base + "/bot": {{status: 999}}},
			status: StatusRefused, httpStatus: 999, reason: "999",
		},
		{name: "plain http", url: "http://docs.example.com/x", status: StatusInvalid, reason: "https"},
		{name: "other scheme", url: "ftp://docs.example.com/x", status: StatusInvalid, reason: "https"},
		{name: "no host", url: "https:///x", status: StatusInvalid, reason: "host"},
		{name: "unparseable", url: "https://docs.example.com/%zz", status: StatusInvalid, reason: "parse"},
		{name: "empty", url: "", status: StatusInvalid, reason: "https"},
		{name: "credentials in the URL", url: withUser, status: StatusInvalid, reason: "credentials"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := checkOne(t, testChecker(newFake(tc.script)), tc.url)
			wantURL := tc.url
			if tc.url == withUser {
				// The result drops the user information.
				wantURL = base + "/x"
			}
			if got.ID != "link" || got.URL != wantURL {
				t.Errorf("identity = %q %q, want link %q", got.ID, got.URL, wantURL)
			}
			if got.Status != tc.status {
				t.Errorf("status = %q, want %q (reason %q)", got.Status, tc.status, got.Reason)
			}
			if got.HTTPStatus != tc.httpStatus {
				t.Errorf("HTTP status = %d, want %d", got.HTTPStatus, tc.httpStatus)
			}
			if got.NewURL != tc.newURL {
				t.Errorf("new URL = %q, want %q", got.NewURL, tc.newURL)
			}
			if got.Reason == "" || !strings.Contains(got.Reason, tc.reason) {
				t.Errorf("reason = %q, want it to mention %q", got.Reason, tc.reason)
			}
			if got.Rule != RuleNone {
				t.Errorf("rule = %q, want none", got.Rule)
			}
		})
	}
}

func TestCheckEmptyIDIsInvalid(t *testing.T) {
	t.Parallel()

	results, err := testChecker(newFake(nil)).Check(context.Background(), []Link{{URL: base + "/x"}})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if len(results) != 1 || results[0].Status != StatusInvalid {
		t.Fatalf("results = %+v, want one invalid result", results)
	}
}

// AC-2: only HEAD, GET only after 405 or 501, a fixed user agent, no cookie
// or authorisation header.
func TestCheckRequestsOnlyRead(t *testing.T) {
	t.Parallel()

	fake := newFake(map[string][]reply{
		"HEAD " + base + "/a":       {{status: 200}},
		"HEAD " + base + "/no-head": {{status: 405}},
		"GET " + base + "/no-head":  {{status: 200}},
		"HEAD " + base + "/missing": {{status: 404}},
		"HEAD " + base + "/locked":  {{status: 403}},
		"HEAD " + base + "/r":       {{status: 302, location: base + "/a"}},
	})
	links := []Link{
		{ID: "a", URL: base + "/a"},
		{ID: "b", URL: base + "/no-head"},
		{ID: "c", URL: base + "/missing"},
		{ID: "d", URL: base + "/locked"},
		{ID: "e", URL: base + "/r"},
	}
	if _, err := testChecker(fake).Check(context.Background(), links); err != nil {
		t.Fatalf("Check: %v", err)
	}

	for _, req := range fake.requests() {
		if req.Method != http.MethodHead && req.Method != http.MethodGet {
			t.Errorf("%s %s: method not HEAD or GET", req.Method, req.URL)
		}
		if got := req.Header.Get("User-Agent"); got != UserAgent {
			t.Errorf("%s %s: user agent %q, want %q", req.Method, req.URL, got, UserAgent)
		}
		for _, h := range []string{"Cookie", "Authorization", "Proxy-Authorization"} {
			if _, ok := req.Header[h]; ok {
				t.Errorf("%s %s: sends %s", req.Method, req.URL, h)
			}
		}
		if len(req.Cookies()) != 0 {
			t.Errorf("%s %s: sends cookies", req.Method, req.URL)
		}
		if req.Body != nil && req.Body != http.NoBody {
			t.Errorf("%s %s: sends a body", req.Method, req.URL)
		}
	}
	if n := fake.count("GET", base+"/no-head"); n != 1 {
		t.Errorf("GET after 405 sent %d times, want 1", n)
	}
	for _, u := range []string{"/a", "/missing", "/locked", "/r"} {
		if n := fake.count("GET", base+u); n != 0 {
			t.Errorf("GET %s sent %d times, want none", u, n)
		}
	}
}

// countingBody is an endless body that counts the bytes read and the closes.
type countingBody struct {
	read   atomic.Int64
	closed atomic.Bool
}

func (b *countingBody) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'x'
	}
	b.read.Add(int64(len(p)))
	return len(p), nil
}

func (b *countingBody) Close() error {
	b.closed.Store(true)
	return nil
}

// AC-2: the body read is bounded and every body is closed.
func TestCheckBoundsBodyRead(t *testing.T) {
	t.Parallel()

	headBody, getBody := &countingBody{}, &countingBody{}
	fake := newFake(map[string][]reply{
		"HEAD " + base + "/big": {{status: 405, body: headBody}},
		"GET " + base + "/big":  {{status: 200, body: getBody}},
	})
	got := checkOne(t, testChecker(fake), base+"/big")
	if got.Status != StatusOK {
		t.Fatalf("status = %q, want ok (reason %q)", got.Status, got.Reason)
	}
	for name, b := range map[string]*countingBody{"HEAD": headBody, "GET": getBody} {
		if n := b.read.Load(); n > MaxBodyBytes {
			t.Errorf("%s body: read %d bytes, want at most %d", name, n, MaxBodyBytes)
		}
		if !b.closed.Load() {
			t.Errorf("%s body: not closed", name)
		}
	}
}

// AC-3: a redirect to plain http or to a non-public address is broken and
// names the rule.
func TestCheckRefusesUnsafeRedirects(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		target string
		rule   Rule
	}{
		{"plain http", "http://docs.example.com/x", RulePlainHTTP},
		{"plain http upper case", "HTTP://docs.example.com/x", RulePlainHTTP},
		{"file scheme", "file:///etc/passwd", RuleOtherScheme},
		{"ftp scheme", "ftp://docs.example.com/x", RuleOtherScheme},
		{"gopher scheme", "gopher://docs.example.com/x", RuleOtherScheme},
		{"javascript scheme", "javascript:alert(1)", RuleOtherScheme},
		{"localhost", "https://localhost/x", RuleLocalhost},
		{"localhost with port", "https://localhost:8443/x", RuleLocalhost},
		{"localhost upper case with dot", "https://LOCALHOST./x", RuleLocalhost},
		{"localhost subdomain", "https://api.localhost/x", RuleLocalhost},
		{"loopback v4", "https://127.0.0.1/x", RuleLoopback},
		{"loopback v4 other", "https://" + ip4(127, 9, 9, 9) + "/x", RuleLoopback},
		{"loopback v6", "https://[::1]/x", RuleLoopback},
		{"private class A", "https://" + ip4(10, 1, 2, 3) + "/x", RulePrivate},
		{"private class B", "https://" + ip4(172, 20, 0, 1) + "/x", RulePrivate},
		{"private class C", "https://" + ip4(192, 168, 7, 7) + "/x", RulePrivate},
		{"private v6 unique local", "https://" + ip6(0xfd, 0x00) + "/x", RulePrivate},
		{"private v4 mapped in v6", "https://[::ffff:" + ip4(10, 0, 0, 9) + "]/x", RulePrivate},
		{"link-local v4", "https://" + ip4(169, 254, 169, 254) + "/x", RuleLinkLocal},
		{"link-local v6", "https://" + ip6(0xfe, 0x80) + "/x", RuleLinkLocal},
		{"shared", "https://" + ip4(100, 64, 0, 1) + "/x", RuleShared},
		{"shared top", "https://" + ip4(100, 127, 255, 254) + "/x", RuleShared},
		{"multicast v4", "https://" + ip4(239, 1, 2, 3) + "/x", RuleMulticast},
		{"multicast v6", "https://" + ip6(0xff, 0x05) + "/x", RuleMulticast},
		{"link-local multicast v4", "https://" + ip4(224, 0, 0, 1) + "/x", RuleLinkLocal},
		{"link-local multicast v6", "https://" + ip6(0xff, 0x02) + "/x", RuleLinkLocal},
		{"unspecified v4", "https://0.0.0.0/x", RuleUnspecified},
		{"unspecified v6", "https://[::]/x", RuleUnspecified},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fake := newFake(map[string][]reply{"HEAD " + base + "/r": {{status: 302, location: tc.target}}})
			got := checkOne(t, testChecker(fake), base+"/r")
			if got.Status != StatusBroken || got.Rule != tc.rule {
				t.Fatalf("got %q rule %q, want broken rule %q (reason %q)", got.Status, got.Rule, tc.rule, got.Reason)
			}
			if !strings.Contains(got.Reason, string(tc.rule)) {
				t.Errorf("reason %q does not name rule %q", got.Reason, tc.rule)
			}
			if got.HTTPStatus != 302 {
				t.Errorf("HTTP status = %d, want 302", got.HTTPStatus)
			}
			if n := len(fake.requests()); n != 1 {
				t.Errorf("sent %d requests, want 1: the unsafe target must not be requested", n)
			}
		})
	}
}

// A redirect to an IPv6 address that carries a refused IPv4 address is
// broken and names the rule of the address it carries; so is such a listed
// link.
func TestCheckRefusesEmbeddedIPv4(t *testing.T) {
	t.Parallel()

	for _, tc := range embeddedCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			target := "https://" + bracket(tc.addr) + "/latest/meta-data/"
			fake := newFake(map[string][]reply{"HEAD " + base + "/r": {{status: 302, location: target}}})
			got := checkOne(t, testChecker(fake), base+"/r")
			if got.Status != StatusBroken || got.Rule != tc.rule {
				t.Fatalf("redirect to %s: got %q rule %q, want broken rule %q (reason %q)", tc.addr, got.Status, got.Rule, tc.rule, got.Reason)
			}
			if n := len(fake.requests()); n != 1 {
				t.Errorf("redirect to %s: sent %d requests, want 1", tc.addr, n)
			}

			listed := newFake(nil)
			got = checkOne(t, testChecker(listed), target)
			if got.Status != StatusBroken || got.Rule != tc.rule {
				t.Fatalf("listed %s: got %q rule %q, want broken rule %q", tc.addr, got.Status, got.Rule, tc.rule)
			}
			if n := len(listed.requests()); n != 0 {
				t.Errorf("listed %s: sent %d requests, want none", tc.addr, n)
			}
		})
	}
}

// A public address, a public name and a NAT64 address that carries a public
// IPv4 address are followed.
func TestCheckFollowsPublicRedirects(t *testing.T) {
	t.Parallel()

	for _, public := range []string{
		"https://" + ip4(192, 0, 2, 10) + "/x",
		"https://" + bracket(publicNAT64) + "/x",
		"https://" + bracket(publicLocalNAT64) + "/x",
		"https://docs.example.org/x",
	} {
		fake := newFake(map[string][]reply{
			"HEAD " + base + "/r": {{status: 302, location: public}},
			"HEAD " + public:      {{status: 200}},
		})
		if got := checkOne(t, testChecker(fake), base+"/r"); got.Status != StatusOK {
			t.Errorf("%s: status = %q, want ok (reason %q)", public, got.Status, got.Reason)
		}
	}
}

// credentialURL is an https URL with a user name and password, built so that
// the source holds nothing that reads as an email address.
func credentialURL(path string) string {
	u := url.URL{Scheme: "https", User: url.UserPassword("token", "hunter2"), Host: "docs.example.com"}
	return u.String() + path
}

// opaqueCredentialURL is credentialURL in the opaque form: the scheme, a
// colon and the user information, with no "//" before it.
func opaqueCredentialURL(path string) string {
	return "https:" + strings.TrimPrefix(credentialURL(path), "https://")
}

// No result repeats a credential: not in the reason of a parse failure, and
// not in the URL of a listed link that carries one.
func TestCheckNeverEchoesCredentials(t *testing.T) {
	t.Parallel()

	leaks := func(t *testing.T, got Result) {
		t.Helper()
		for _, field := range []string{got.URL, got.Reason, got.NewURL} {
			if strings.Contains(field, "token") || strings.Contains(field, "hunter2") {
				t.Errorf("result %+v repeats the credential", got)
			}
		}
	}

	t.Run("unparseable location", func(t *testing.T) {
		t.Parallel()

		fake := newFake(map[string][]reply{"HEAD " + base + "/r": {{status: 302, location: credentialURL("/%zz")}}})
		got := checkOne(t, testChecker(fake), base+"/r")
		if got.Status != StatusBroken || !strings.Contains(got.Reason, "unparseable") {
			t.Errorf("got %q reason %q, want broken and unparseable", got.Status, got.Reason)
		}
		leaks(t, got)
	})
	t.Run("unparseable listed URL", func(t *testing.T) {
		t.Parallel()

		got := checkOne(t, testChecker(newFake(nil)), credentialURL("/%zz"))
		if got.Status != StatusInvalid || !strings.Contains(got.Reason, "parse") {
			t.Errorf("got %q reason %q, want invalid and parse", got.Status, got.Reason)
		}
		if got.URL != base+"/%zz" {
			t.Errorf("URL = %q, want %q", got.URL, base+"/%zz")
		}
		leaks(t, got)
	})
	t.Run("listed URL with credentials", func(t *testing.T) {
		t.Parallel()

		fake := newFake(nil)
		got := checkOne(t, testChecker(fake), credentialURL("/x"))
		if got.Status != StatusInvalid || got.URL != base+"/x" {
			t.Errorf("got %q URL %q, want invalid and %q", got.Status, got.URL, base+"/x")
		}
		if n := len(fake.requests()); n != 0 {
			t.Errorf("sent %d requests, want none", n)
		}
		leaks(t, got)
	})
	for _, tc := range []struct{ name, in, want string }{
		{"listed opaque URL with credentials", opaqueCredentialURL("/x"), "https:docs.example.com/x"},
		{"unparseable listed opaque URL", opaqueCredentialURL("/x#%zz"), "https:docs.example.com/x#%zz"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fake := newFake(nil)
			got := checkOne(t, testChecker(fake), tc.in)
			if got.Status != StatusInvalid || got.URL != tc.want {
				t.Errorf("got %q URL %q, want invalid and %q (reason %q)", got.Status, got.URL, tc.want, got.Reason)
			}
			if n := len(fake.requests()); n != 0 {
				t.Errorf("sent %d requests, want none", n)
			}
			leaks(t, got)
		})
	}
	t.Run("location with credentials", func(t *testing.T) {
		t.Parallel()

		fake := newFake(map[string][]reply{"HEAD " + base + "/r": {{status: 302, location: credentialURL("/x")}}})
		got := checkOne(t, testChecker(fake), base+"/r")
		if got.Status != StatusBroken {
			t.Errorf("got %q, want broken", got.Status)
		}
		leaks(t, got)
	})
}

// wrappedClientDoer delegates to an *http.Client without having concrete type
// *http.Client, exercising the generic Doer error handling path in Checker.
type wrappedClientDoer struct {
	client *http.Client
}

func (w wrappedClientDoer) Do(req *http.Request) (*http.Response, error) {
	return w.client.Do(req)
}

// AC-1: with the real production HTTP client against an httptest TLS server,
// redirect errors and blocks preserve the redirect HTTP status and never copy
// sensitive redirect userinfo, query parameters, fragments or headers into
// Result.Reason.
func TestCheckRealClientRedirectErrors(t *testing.T) {
	t.Parallel()

	const (
		secretQueryKey = "session"
		secretQueryVal = "s3cr3tval"
		secretFrag     = "privfrag"
		secretHeader   = "hdrsecret99"
	)
	checkNoLeaks := func(t *testing.T, got Result) {
		t.Helper()
		forbidden := []string{"token", "hunter2", secretQueryKey, secretQueryVal, secretFrag, secretHeader}
		for _, field := range []string{got.URL, got.Reason, got.NewURL} {
			for _, bad := range forbidden {
				if strings.Contains(field, bad) {
					t.Errorf("result %+v leaked %q", got, bad)
				}
			}
		}
	}

	unparseableLoc := credentialURL("/%zz") + "?" + secretQueryKey + "=" + secretQueryVal + "#" + secretFrag
	credLoc := credentialURL("/next") + "?" + secretQueryKey + "=" + secretQueryVal + "#" + secretFrag
	dropLoc := "https://example.com/drop?" + secretQueryKey + "=" + secretQueryVal + "#" + secretFrag

	mux := http.NewServeMux()
	mux.HandleFunc("/unparseable", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Debug-Secret", secretHeader)
		w.Header().Set("Location", unparseableLoc)
		w.WriteHeader(http.StatusFound)
	})
	mux.HandleFunc("/cred", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Debug-Secret", secretHeader)
		w.Header().Set("Location", credLoc)
		w.WriteHeader(http.StatusFound)
	})
	mux.HandleFunc("/to-drop", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Debug-Secret", secretHeader)
		w.Header().Set("Location", dropLoc)
		w.WriteHeader(http.StatusFound)
	})
	mux.HandleFunc("/drop", func(w http.ResponseWriter, _ *http.Request) {
		if hj, ok := w.(http.Hijacker); ok {
			conn, _, err := hj.Hijack()
			if err == nil {
				_ = conn.Close()
				return
			}
		}
		w.WriteHeader(http.StatusInternalServerError)
	})
	mux.HandleFunc("/malformed-header", func(w http.ResponseWriter, _ *http.Request) {
		if hj, ok := w.(http.Hijacker); ok {
			conn, rw, err := hj.Hijack()
			if err == nil {
				_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nX-Debug-Secret " + secretHeader + "\r\n\r\n")
				_ = rw.Flush()
				_ = conn.Close()
				return
			}
		}
		w.WriteHeader(http.StatusInternalServerError)
	})
	srv, pool := tlsServer(t, mux, tls.VersionTLS12, 0)

	newTestClient := func() *http.Client {
		c := newClient(clientConfig{rootCAs: pool, dialTo: srv.Listener.Addr().String(), unguarded: true})
		t.Cleanup(c.CloseIdleConnections)
		return c
	}

	t.Run("production client unparseable redirect location", func(t *testing.T) {
		t.Parallel()

		got := checkOne(t, testChecker(newTestClient()), "https://example.com/unparseable")
		if got.Status != StatusBroken {
			t.Fatalf("status = %q, want broken (reason %q)", got.Status, got.Reason)
		}
		if got.HTTPStatus != http.StatusFound {
			t.Errorf("HTTPStatus = %d, want %d (reason %q)", got.HTTPStatus, http.StatusFound, got.Reason)
		}
		if !strings.Contains(got.Reason, "unparseable") {
			t.Errorf("reason = %q, want it to mention unparseable", got.Reason)
		}
		checkNoLeaks(t, got)
	})

	t.Run("production client transport failure after redirect with sensitive query", func(t *testing.T) {
		t.Parallel()

		got := checkOne(t, testChecker(newTestClient()), "https://example.com/to-drop")
		if got.Status != StatusBroken {
			t.Fatalf("status = %q, want broken (reason %q)", got.Status, got.Reason)
		}
		if got.HTTPStatus != http.StatusFound {
			t.Errorf("HTTPStatus = %d, want %d (reason %q)", got.HTTPStatus, http.StatusFound, got.Reason)
		}
		checkNoLeaks(t, got)
	})

	t.Run("production client redirect with credentials and sensitive query", func(t *testing.T) {
		t.Parallel()

		got := checkOne(t, testChecker(newTestClient()), "https://example.com/cred")
		if got.Status != StatusBroken {
			t.Fatalf("status = %q, want broken (reason %q)", got.Status, got.Reason)
		}
		if got.HTTPStatus != http.StatusFound {
			t.Errorf("HTTPStatus = %d, want %d (reason %q)", got.HTTPStatus, http.StatusFound, got.Reason)
		}
		checkNoLeaks(t, got)
	})

	t.Run("wrapped doer with blocking CheckRedirect preserves status and omits location", func(t *testing.T) {
		t.Parallel()

		c := newTestClient()
		c.CheckRedirect = func(*http.Request, []*http.Request) error {
			return errors.New("redirect blocked by policy")
		}
		got := checkOne(t, testChecker(wrappedClientDoer{client: c}), "https://example.com/cred")
		if got.Status != StatusBroken {
			t.Fatalf("status = %q, want broken (reason %q)", got.Status, got.Reason)
		}
		if got.HTTPStatus != http.StatusFound {
			t.Errorf("HTTPStatus = %d, want %d (reason %q)", got.HTTPStatus, http.StatusFound, got.Reason)
		}
		checkNoLeaks(t, got)
	})

	t.Run("wrapped doer unparseable location error redacts raw location and keeps 302", func(t *testing.T) {
		t.Parallel()

		got := checkOne(t, testChecker(wrappedClientDoer{client: newTestClient()}), "https://example.com/unparseable")
		if got.Status != StatusBroken {
			t.Fatalf("status = %q, want broken (reason %q)", got.Status, got.Reason)
		}
		if got.HTTPStatus != http.StatusFound {
			t.Errorf("HTTPStatus = %d, want %d (reason %q)", got.HTTPStatus, http.StatusFound, got.Reason)
		}
		if !strings.Contains(got.Reason, "unparseable") {
			t.Errorf("reason = %q, want it to mention unparseable", got.Reason)
		}
		checkNoLeaks(t, got)
	})

	t.Run("production client wrapped malformed header transport error redacts raw header", func(t *testing.T) {
		t.Parallel()

		got := checkOne(t, testChecker(newTestClient()), "https://example.com/malformed-header")
		if got.Status != StatusBroken {
			t.Fatalf("status = %q, want broken (reason %q)", got.Status, got.Reason)
		}
		if strings.Contains(got.Reason, "X-Debug-Secret") {
			t.Errorf("reason = %q, leaked header name", got.Reason)
		}
		checkNoLeaks(t, got)
	})
}

// nilResponseDoer returns a nil response and nil error on the second request,
// exercising the empty-response path after following a redirect.
type nilResponseDoer struct {
	target string
}

func (d nilResponseDoer) Do(req *http.Request) (*http.Response, error) {
	if req.URL.String() == d.target {
		return nil, nil
	}
	return &http.Response{
		StatusCode: http.StatusFound,
		Header:     http.Header{"Location": {d.target}},
		Body:       io.NopCloser(strings.NewReader("")),
		Request:    req,
	}, nil
}

// Redirect Location values must never leak custom schemes, hosts, or paths
// into Result.Reason.
func TestCheckNeverLeaksRedirectLocationIntoReason(t *testing.T) {
	t.Parallel()

	const (
		customScheme = "custom-secret-scheme"
		secretHost   = "private-target.example.org"
		secretPath   = "/secret-redirect-path"
	)

	t.Run("redirect to custom scheme omits scheme text", func(t *testing.T) {
		t.Parallel()

		loc := customScheme + "://" + secretHost + secretPath
		fake := newFake(map[string][]reply{"HEAD " + base + "/r": {{status: http.StatusFound, location: loc}}})
		got := checkOne(t, testChecker(fake), base+"/r")
		if got.Status != StatusBroken || got.Rule != RuleOtherScheme {
			t.Fatalf("got %q rule %q, want broken rule %q (reason %q)", got.Status, got.Rule, RuleOtherScheme, got.Reason)
		}
		if got.HTTPStatus != http.StatusFound {
			t.Errorf("HTTPStatus = %d, want %d", got.HTTPStatus, http.StatusFound)
		}
		if !strings.Contains(got.Reason, string(RuleOtherScheme)) {
			t.Errorf("reason = %q, want it to mention rule %q", got.Reason, RuleOtherScheme)
		}
		for _, leaked := range []string{customScheme, secretHost, secretPath} {
			if strings.Contains(got.Reason, leaked) {
				t.Errorf("reason = %q, leaked %q from redirect Location", got.Reason, leaked)
			}
		}
	})

	t.Run("transport failure after redirect omits redirected URL", func(t *testing.T) {
		t.Parallel()

		loc := "https://" + secretHost + secretPath
		fake := newFake(map[string][]reply{
			"HEAD " + base + "/r": {{status: http.StatusFound, location: loc}},
			"HEAD " + loc:         {{err: errors.New("connection reset")}},
		})
		got := checkOne(t, testChecker(fake), base+"/r")
		if got.Status != StatusBroken {
			t.Fatalf("status = %q, want broken (reason %q)", got.Status, got.Reason)
		}
		if got.HTTPStatus != http.StatusFound {
			t.Errorf("HTTPStatus = %d, want %d", got.HTTPStatus, http.StatusFound)
		}
		if !strings.Contains(got.Reason, reasonConnectionReset) {
			t.Errorf("reason = %q, want it to mention %q", got.Reason, reasonConnectionReset)
		}
		for _, leaked := range []string{secretHost, secretPath} {
			if strings.Contains(got.Reason, leaked) {
				t.Errorf("reason = %q, leaked %q from redirect Location", got.Reason, leaked)
			}
		}
	})

	t.Run("empty response after redirect omits redirected URL", func(t *testing.T) {
		t.Parallel()

		loc := "https://" + secretHost + secretPath
		got := checkOne(t, testChecker(nilResponseDoer{target: loc}), base+"/r")
		if got.Status != StatusBroken {
			t.Fatalf("status = %q, want broken (reason %q)", got.Status, got.Reason)
		}
		if got.HTTPStatus != http.StatusFound {
			t.Errorf("HTTPStatus = %d, want %d", got.HTTPStatus, http.StatusFound)
		}
		if !strings.Contains(got.Reason, reasonEmptyResponse) {
			t.Errorf("reason = %q, want it to mention %q", got.Reason, reasonEmptyResponse)
		}
		for _, leaked := range []string{secretHost, secretPath} {
			if strings.Contains(got.Reason, leaked) {
				t.Errorf("reason = %q, leaked %q from redirect Location", got.Reason, leaked)
			}
		}
	})

	t.Run("production client drop after redirect omits redirected path", func(t *testing.T) {
		t.Parallel()

		mux := http.NewServeMux()
		mux.HandleFunc("/start", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "https://example.com"+secretPath)
			w.WriteHeader(http.StatusFound)
		})
		mux.HandleFunc(secretPath, func(w http.ResponseWriter, _ *http.Request) {
			if hj, ok := w.(http.Hijacker); ok {
				conn, _, err := hj.Hijack()
				if err == nil {
					_ = conn.Close()
					return
				}
			}
			w.WriteHeader(http.StatusInternalServerError)
		})
		srv, pool := tlsServer(t, mux, tls.VersionTLS12, 0)
		client := newClient(clientConfig{rootCAs: pool, dialTo: srv.Listener.Addr().String(), unguarded: true})
		t.Cleanup(client.CloseIdleConnections)

		got := checkOne(t, testChecker(client), "https://example.com/start")
		if got.Status != StatusBroken {
			t.Fatalf("status = %q, want broken (reason %q)", got.Status, got.Reason)
		}
		if got.HTTPStatus != http.StatusFound {
			t.Errorf("HTTPStatus = %d, want %d", got.HTTPStatus, http.StatusFound)
		}
		if strings.Contains(got.Reason, secretPath) {
			t.Errorf("reason = %q, leaked %q from redirect Location", got.Reason, secretPath)
		}
	})

	t.Run("refused address after redirect omits refused IP and host", func(t *testing.T) {
		t.Parallel()

		refusedIP := netip.AddrFrom4([4]byte{10, 20, 30, 40})
		loc := "https://" + secretHost + secretPath
		fake := newFake(map[string][]reply{
			"HEAD " + base + "/r": {{status: http.StatusFound, location: loc}},
			"HEAD " + loc:         {{err: &UnsafeAddressError{Addr: refusedIP, Rule: RulePrivate}}},
		})
		got := checkOne(t, testChecker(fake), base+"/r")
		if got.Status != StatusBroken || got.Rule != RulePrivate {
			t.Fatalf("got %q rule %q, want broken rule %q (reason %q)", got.Status, got.Rule, RulePrivate, got.Reason)
		}
		if got.HTTPStatus != http.StatusFound {
			t.Errorf("HTTPStatus = %d, want %d", got.HTTPStatus, http.StatusFound)
		}
		if got.NewURL != "" {
			t.Errorf("NewURL = %q, want empty", got.NewURL)
		}
		if !strings.Contains(got.Reason, string(RulePrivate)) {
			t.Errorf("reason = %q, want it to mention rule %q", got.Reason, RulePrivate)
		}
		if !strings.Contains(got.Reason, reasonRefusedAddress) {
			t.Errorf("reason = %q, want it to mention %q", got.Reason, reasonRefusedAddress)
		}
		for _, leaked := range []string{refusedIP.String(), secretHost, secretPath} {
			if strings.Contains(got.Reason, leaked) {
				t.Errorf("reason = %q, leaked %q after redirect", got.Reason, leaked)
			}
		}
	})
}

// Wrapped HTTP transport errors never leak raw header text, URLs with
// sensitive queries/fragments, or credentials into Result.Reason.
func TestCheckRedactsWrappedTransportErrors(t *testing.T) {
	t.Parallel()

	const (
		secretHeader       = "hdrsecret99"
		secretCustomHeader = "X-Custom-Secret"
		secretCustomValue  = "top-secret-token-123"
		secretQuery        = "s3cr3tval"
		secretFrag         = "privfrag"
	)
	credLoc := credentialURL("/next") + "?session=" + secretQuery + "#" + secretFrag
	opaqueLoc := opaqueCredentialURL("/next") + "?session=" + secretQuery + "#" + secretFrag
	forbidden := []string{
		"token", "hunter2", "session",
		secretQuery, secretFrag, secretHeader, "X-Debug-Secret",
		secretCustomHeader, secretCustomValue,
	}

	cases := []struct {
		name string
		err  error
		want string
	}{
		{
			name: "wrapped textproto malformed MIME header",
			err: fmt.Errorf(
				"net/http: HTTP/1.x transport connection broken: %w",
				textproto.ProtocolError("malformed MIME header line: X-Debug-Secret: "+secretHeader),
			),
			want: "malformed response header",
		},
		{
			name: "string-wrapped malformed MIME header",
			err:  errors.New("transport wrapper: malformed MIME header line: X-Debug-Secret " + secretHeader),
			want: "malformed response header",
		},
		{
			name: "wrapped malformed HTTP status line",
			err:  fmt.Errorf("net/http: HTTP/1.x transport connection broken: %w", errors.New(`malformed HTTP response "X-Debug-Secret: `+secretHeader+`"`)),
			want: "malformed HTTP response",
		},
		{
			name: "wrapped invalid header value",
			err:  fmt.Errorf("roundtrip failed: %w", errors.New("net/http: invalid header field value for X-Debug-Secret: "+secretHeader)),
			want: "malformed response header",
		},
		{
			name: "wrapped bad content-length header",
			err:  fmt.Errorf("net/http: HTTP/1.x transport connection broken: %w", errors.New(`bad Content-Length "`+secretHeader+`"`)),
			want: "malformed response header",
		},
		{
			name: "wrapped multi-line raw headers",
			err:  fmt.Errorf("upstream failed:\r\nLocation: %s\r\nX-Debug-Secret: %s", credLoc, secretHeader),
			want: "malformed HTTP response",
		},
		{
			name: "wrapped raw bearer auth text",
			err:  errors.New("upstream rejected: Authorization: Bearer " + secretHeader),
			want: reasonTransportError,
		},
		{
			name: "wrapped error embedding credential URL",
			err:  fmt.Errorf("proxy dial %s: connection refused", credLoc),
			want: reasonConnectionRefused,
		},
		{
			name: "wrapped error embedding opaque credential URL",
			err:  fmt.Errorf("proxy dial %s: connection refused", opaqueLoc),
			want: reasonConnectionRefused,
		},
		{
			name: "unclassified wrapped transport error with custom secret header",
			err:  fmt.Errorf("roundtrip failed: %w", errors.New(secretCustomHeader+": "+secretCustomValue)),
			want: reasonTransportError,
		},
		{
			name: "unclassified wrapped url.Error with custom secret header",
			err: fmt.Errorf("transport wrapper: %w", &url.Error{
				Op:  http.MethodHead,
				URL: credLoc,
				Err: errors.New(secretCustomHeader + ": " + secretCustomValue),
			}),
			want: reasonTransportError,
		},
		{
			name: "benign wrapped transport error preserved",
			err:  fmt.Errorf("dial tcp: %w", errors.New("connection reset")),
			want: reasonConnectionReset,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fake := newFake(map[string][]reply{"HEAD " + base + "/x": {{err: tc.err}}})
			got := checkOne(t, testChecker(fake), base+"/x")
			if got.Status != StatusBroken {
				t.Fatalf("status = %q, want broken (reason %q)", got.Status, got.Reason)
			}
			if !strings.Contains(got.Reason, tc.want) {
				t.Errorf("reason = %q, want it to mention %q", got.Reason, tc.want)
			}
			for _, bad := range forbidden {
				if strings.Contains(got.Reason, bad) {
					t.Errorf("reason = %q, leaked %q", got.Reason, bad)
				}
			}
		})
	}
}

func TestWithoutUserinfo(t *testing.T) {
	t.Parallel()

	cases := []struct{ in, want string }{
		{base + "/x", base + "/x"},
		{credentialURL("/x"), base + "/x"},
		{credentialURL("/%zz"), base + "/%zz"},
		{credentialURL("?q=%zz"), base + "?q=%zz"},
		{"https://docs.example.com/%zz@x", "https://docs.example.com/%zz@x"},
		{"no scheme %zz", "no scheme %zz"},
		{opaqueCredentialURL("/x"), "https:docs.example.com/x"},
		{opaqueCredentialURL("/x#%zz"), "https:docs.example.com/x#%zz"},
		{opaqueCredentialURL("/x?q=1#%zz"), "https:docs.example.com/x?q=1#%zz"},
		{"//" + strings.TrimPrefix(credentialURL("/%zz"), "https://"), "//docs.example.com/%zz"},
	}
	for _, tc := range cases {
		if got := withoutUserinfo(tc.in); got != tc.want {
			t.Errorf("withoutUserinfo(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// The listed link itself is held to the same address rules.
func TestCheckRefusesUnsafeLink(t *testing.T) {
	t.Parallel()

	fake := newFake(nil)
	got := checkOne(t, testChecker(fake), "https://"+ip4(10, 9, 9, 9)+"/x")
	if got.Status != StatusBroken || got.Rule != RulePrivate {
		t.Fatalf("got %q rule %q, want broken rule private", got.Status, got.Rule)
	}
	if n := len(fake.requests()); n != 0 {
		t.Errorf("sent %d requests, want none", n)
	}
}

// AC-3: temporary redirects are followed up to MaxRedirects.
func TestCheckRedirectHopLimit(t *testing.T) {
	t.Parallel()

	chain := func(hops int) map[string][]reply {
		script := map[string][]reply{}
		for i := range hops {
			script["HEAD "+base+"/"+strconv.Itoa(i)] = []reply{{status: 302, location: base + "/" + strconv.Itoa(i+1)}}
		}
		script["HEAD "+base+"/"+strconv.Itoa(hops)] = []reply{{status: 200}}
		return script
	}

	if got := checkOne(t, testChecker(newFake(chain(MaxRedirects))), base+"/0"); got.Status != StatusOK {
		t.Errorf("%d redirects: status %q, want ok (reason %q)", MaxRedirects, got.Status, got.Reason)
	}
	fake := newFake(chain(MaxRedirects + 1))
	got := checkOne(t, testChecker(fake), base+"/0")
	if got.Status != StatusBroken || !strings.Contains(got.Reason, "redirects") {
		t.Errorf("%d redirects: status %q reason %q, want broken naming redirects", MaxRedirects+1, got.Status, got.Reason)
	}
	if n := len(fake.requests()); n != MaxRedirects+1 {
		t.Errorf("sent %d requests, want %d", n, MaxRedirects+1)
	}

	loop := newFake(map[string][]reply{"HEAD " + base + "/loop": {{status: 307, location: base + "/loop"}}})
	if got := checkOne(t, testChecker(loop), base+"/loop"); got.Status != StatusBroken {
		t.Errorf("redirect loop: status %q, want broken", got.Status)
	}
}

// AC-4: one retry for 429 and 5xx, none for other statuses.
func TestCheckRetriesOnce(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		first  int
		second int
		want   Status
		sends  int
	}{
		{"503 then 200", 503, 200, StatusOK, 2},
		{"500 then 500", 500, 500, StatusBroken, 2},
		{"429 then 200", 429, 200, StatusOK, 2},
		{"429 then 429", 429, 429, StatusRefused, 2},
		{"404 is not retried", 404, 200, StatusBroken, 1},
		{"403 is not retried", 403, 200, StatusRefused, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fake := newFake(map[string][]reply{"HEAD " + base + "/x": {{status: tc.first}, {status: tc.second}}})
			got := checkOne(t, testChecker(fake), base+"/x")
			if got.Status != tc.want {
				t.Errorf("status = %q, want %q", got.Status, tc.want)
			}
			if n := fake.count("HEAD", base+"/x"); n != tc.sends {
				t.Errorf("sent %d requests, want %d", n, tc.sends)
			}
		})
	}
}

// AC-4: the GET fallback is retried too.
func TestCheckRetriesGETFallback(t *testing.T) {
	t.Parallel()

	fake := newFake(map[string][]reply{
		"HEAD " + base + "/x": {{status: 405}},
		"GET " + base + "/x":  {{status: 502}, {status: 200}},
	})
	if got := checkOne(t, testChecker(fake), base+"/x"); got.Status != StatusOK {
		t.Fatalf("status = %q, want ok (reason %q)", got.Status, got.Reason)
	}
	if n := fake.count("GET", base+"/x"); n != 2 {
		t.Errorf("GET sent %d times, want 2", n)
	}
}

// AC-1: a request that fails after a response arrived keeps that response's
// status: a failed retry after 503 or 429, or a failed GET after 405.
func TestCheckKeepsLastStatusOnFailure(t *testing.T) {
	t.Parallel()

	reset := errors.New("connection reset")
	unsafeAddr := &UnsafeAddressError{Addr: netip.AddrFrom4([4]byte{10, 0, 0, 1}), Rule: RulePrivate}
	cases := []struct {
		name       string
		script     map[string][]reply
		httpStatus int
		rule       Rule
	}{
		{
			name:       "transport failure on the retry after 503",
			script:     map[string][]reply{"HEAD " + base + "/x": {{status: 503}, {err: reset}}},
			httpStatus: 503,
		},
		{
			name:       "transport failure on the retry after 429",
			script:     map[string][]reply{"HEAD " + base + "/x": {{status: 429}, {err: reset}}},
			httpStatus: 429,
		},
		{
			name:       "failed GET after HEAD 405",
			script:     map[string][]reply{"HEAD " + base + "/x": {{status: 405}}, "GET " + base + "/x": {{err: reset}}},
			httpStatus: 405,
		},
		{
			name:       "failed GET retry after HEAD 405 and GET 502",
			script:     map[string][]reply{"HEAD " + base + "/x": {{status: 405}}, "GET " + base + "/x": {{status: 502}, {err: reset}}},
			httpStatus: 502,
		},
		{
			name:       "refused address on the retry after 503",
			script:     map[string][]reply{"HEAD " + base + "/x": {{status: 503}, {err: unsafeAddr}}},
			httpStatus: 503,
			rule:       RulePrivate,
		},
		{
			name: "transport failure after a redirect",
			script: map[string][]reply{
				"HEAD " + base + "/x": {{status: 302, location: base + "/y"}},
				"HEAD " + base + "/y": {{err: reset}},
			},
			httpStatus: 302,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := checkOne(t, testChecker(newFake(tc.script)), base+"/x")
			if got.Status != StatusBroken {
				t.Errorf("status = %q, want broken (reason %q)", got.Status, got.Reason)
			}
			if got.HTTPStatus != tc.httpStatus {
				t.Errorf("HTTP status = %d, want %d (reason %q)", got.HTTPStatus, tc.httpStatus, got.Reason)
			}
			if got.Rule != tc.rule {
				t.Errorf("rule = %q, want %q", got.Rule, tc.rule)
			}
		})
	}
}

// AC-1, AC-3: a moved link's new URL keeps the fragment of the redirect's
// location, or inherits the listed fragment when the location names none;
// no request carries a fragment.
func TestCheckMovedKeepsFragment(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		url    string
		script map[string][]reply
		newURL string
	}{
		{
			name: "fragment of the location",
			url:  base + "/old",
			script: map[string][]reply{
				"HEAD " + base + "/old":   {{status: 301, location: "/guide#installation"}},
				"HEAD " + base + "/guide": {{status: 200}},
			},
			newURL: base + "/guide#installation",
		},
		{
			name: "listed fragment inherited",
			url:  base + "/old#setup",
			script: map[string][]reply{
				"HEAD " + base + "/old": {{status: 308, location: base + "/new"}},
				"HEAD " + base + "/new": {{status: 200}},
			},
			newURL: base + "/new#setup",
		},
		{
			name: "location fragment replaces the listed one",
			url:  base + "/old#setup",
			script: map[string][]reply{
				"HEAD " + base + "/old":   {{status: 301, location: "/guide#installation"}},
				"HEAD " + base + "/guide": {{status: 200}},
			},
			newURL: base + "/guide#installation",
		},
		{
			name: "fragment carried through a second permanent redirect",
			url:  base + "/a",
			script: map[string][]reply{
				"HEAD " + base + "/a": {{status: 301, location: "/b#part"}},
				"HEAD " + base + "/b": {{status: 308, location: "/c"}},
				"HEAD " + base + "/c": {{status: 200}},
			},
			newURL: base + "/c#part",
		},
		{
			name: "explicit empty location fragment clears the listed one",
			url:  base + "/old#setup",
			script: map[string][]reply{
				"HEAD " + base + "/old":   {{status: 301, location: "/guide#"}},
				"HEAD " + base + "/guide": {{status: 200}},
			},
			newURL: base + "/guide",
		},
		{
			name: "explicit empty location fragment stays cleared across redirects",
			url:  base + "/old#setup",
			script: map[string][]reply{
				"HEAD " + base + "/old":   {{status: 301, location: "/mid#"}},
				"HEAD " + base + "/mid":   {{status: 301, location: "/final"}},
				"HEAD " + base + "/final": {{status: 200}},
			},
			newURL: base + "/final",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fake := newFake(tc.script)
			got := checkOne(t, testChecker(fake), tc.url)
			if got.Status != StatusMoved || got.NewURL != tc.newURL {
				t.Errorf("got %q new URL %q, want moved %q (reason %q)", got.Status, got.NewURL, tc.newURL, got.Reason)
			}
			if got.URL != tc.url {
				t.Errorf("URL = %q, want %q", got.URL, tc.url)
			}
			for _, req := range fake.requests() {
				if req.URL.Fragment != "" || strings.Contains(req.URL.String(), "#") {
					t.Errorf("%s %s: request carries a fragment", req.Method, req.URL)
				}
			}
		})
	}
}

// AC-4: each request has its own timeout, and a timed-out link does not stop
// the others.
func TestCheckPerRequestTimeout(t *testing.T) {
	t.Parallel()

	fake := newFake(map[string][]reply{
		"HEAD " + base + "/slow": {{block: true}},
		"HEAD " + base + "/fast": {{status: 200}},
	})
	c := testChecker(fake)
	// The slow link waits this long; the fast one must answer within it.
	c.timeout = time.Second

	start := time.Now()
	results, err := c.Check(context.Background(), []Link{{ID: "slow", URL: base + "/slow"}, {ID: "fast", URL: base + "/fast"}})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	// Without the timeout the blocked request never returns.
	t.Logf("request timeout %v: the run took %v", c.timeout, time.Since(start))
	if results[0].ID != "fast" || results[0].Status != StatusOK {
		t.Errorf("fast link: %+v, want ok", results[0])
	}
	if results[1].ID != "slow" || results[1].Status != StatusBroken || !strings.Contains(results[1].Reason, "timed out") {
		t.Errorf("slow link: %+v, want broken and timed out", results[1])
	}
}

// AC-4: at most MaxConcurrent requests at once, and the run does use them.
func TestCheckConcurrencyLimit(t *testing.T) {
	t.Parallel()

	var inflight, peak atomic.Int32
	reached := make(chan struct{})
	var once sync.Once
	fake := newFake(nil)
	fake.onEnter = func() {
		n := inflight.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		if n == MaxConcurrent {
			once.Do(func() { close(reached) })
		}
		select {
		case <-reached:
		case <-time.After(time.Minute):
		}
	}
	fake.onLeave = func() { inflight.Add(-1) }

	links := make([]Link, 3*MaxConcurrent)
	for i := range links {
		links[i] = Link{ID: "l" + strconv.Itoa(i), URL: base + "/" + strconv.Itoa(i)}
	}
	if _, err := testChecker(fake).Check(context.Background(), links); err != nil {
		t.Fatalf("Check: %v", err)
	}
	if p := peak.Load(); p != MaxConcurrent {
		t.Errorf("peak requests in flight = %d, want %d", p, MaxConcurrent)
	}
}

// AC-4: results are sorted by ID whatever the input order.
func TestCheckSortsByID(t *testing.T) {
	t.Parallel()

	links := []Link{
		{ID: "zeta", URL: base + "/z"},
		{ID: "alpha", URL: base + "/a"},
		{ID: "mu", URL: base + "/m"},
		{ID: "beta", URL: "http://docs.example.com/b"},
	}
	results, err := testChecker(newFake(nil)).Check(context.Background(), links)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	var ids []string
	for _, r := range results {
		ids = append(ids, r.ID)
	}
	if got := strings.Join(ids, ","); got != "alpha,beta,mu,zeta" {
		t.Errorf("order = %s, want alpha,beta,mu,zeta", got)
	}
}

// AC-4: an ended context stops the run and returns its error.
func TestCheckStopsWhenContextEnds(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	var calls atomic.Int32
	fake := newFake(nil)
	fake.onEnter = func() {
		if calls.Add(1) == 1 {
			cancel()
		}
	}
	links := make([]Link, 50)
	for i := range links {
		links[i] = Link{ID: strconv.Itoa(i), URL: base + "/" + strconv.Itoa(i)}
	}
	results, err := testChecker(fake).Check(ctx, links)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if results != nil {
		t.Errorf("results = %d entries, want none", len(results))
	}
	if n := calls.Load(); n > MaxConcurrent {
		t.Errorf("sent %d requests after the context ended, want at most %d", n, MaxConcurrent)
	}

	done, stop := context.WithCancel(context.Background())
	stop()
	fake2 := newFake(nil)
	if _, err := testChecker(fake2).Check(done, links); !errors.Is(err, context.Canceled) {
		t.Fatalf("ended context: err = %v, want context.Canceled", err)
	}
	if n := len(fake2.requests()); n != 0 {
		t.Errorf("ended context: sent %d requests, want none", n)
	}
}

// The retry wait ends with the context.
func TestCheckRetryWaitStopsWithContext(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	fake := newFake(map[string][]reply{"HEAD " + base + "/x": {{status: 503}}})
	fake.onEnter = cancel
	c := testChecker(fake)
	c.retryDelay = time.Hour

	start := time.Now()
	_, err := c.Check(ctx, []Link{{ID: "x", URL: base + "/x"}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	// A run that ignored the context would wait an hour before the retry.
	t.Logf("the run took %v after the context ended", time.Since(start))
}

// The checker never sends a URL whose parse would differ from the listed one.
func TestCheckSendsListedURL(t *testing.T) {
	t.Parallel()

	u := base + "/path?q=1#frag"
	fake := newFake(map[string][]reply{"HEAD " + base + "/path?q=1": {{status: 200}}})
	if got := checkOne(t, testChecker(fake), u); got.Status != StatusOK {
		t.Fatalf("status = %q, want ok (reason %q)", got.Status, got.Reason)
	}
	reqs := fake.requests()
	if len(reqs) != 1 {
		t.Fatalf("sent %d requests, want 1", len(reqs))
	}
	want, _ := url.Parse(base + "/path?q=1")
	if reqs[0].URL.String() != want.String() {
		t.Errorf("sent %s, want %s", reqs[0].URL, want)
	}
}
