// Package linkcheck reports the health of reference links: whether each one
// still answers, has moved, is broken, refuses automated clients or is not a
// valid https URL. It only reads: it sends HEAD, falls back to GET only when
// HEAD is not allowed, sends a fixed user agent and no cookies or
// credentials, and refuses to follow a redirect to plain http or to a local,
// private or otherwise non-public address.
package linkcheck

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/textproto"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

// Status is the one verdict a link gets.
type Status string

// Link verdicts.
const (
	// StatusOK means the link answered with a success status.
	StatusOK Status = "ok"
	// StatusMoved means the link answers through a permanent redirect; the
	// result carries the new URL.
	StatusMoved Status = "moved"
	// StatusBroken means the link does not answer with a success status, or
	// leads somewhere the checker will not go.
	StatusBroken Status = "broken"
	// StatusRefused means the site refuses automated clients.
	StatusRefused Status = "refused"
	// StatusInvalid means the link is not a usable https URL.
	StatusInvalid Status = "invalid"
)

// Rule names the safety rule that stopped a redirect or a connection.
type Rule string

// Safety rules.
const (
	// RuleNone means no safety rule applied.
	RuleNone Rule = ""
	// RulePlainHTTP refuses a redirect to an http URL.
	RulePlainHTTP Rule = "plain-http"
	// RuleOtherScheme refuses a redirect to a scheme other than https or
	// http.
	RuleOtherScheme Rule = "other-scheme"
	// RuleLocalhost refuses the name localhost and its subdomains.
	RuleLocalhost Rule = "localhost"
	// RuleLoopback refuses loopback addresses.
	RuleLoopback Rule = "loopback"
	// RulePrivate refuses private addresses (RFC 1918 and IPv6 unique local).
	RulePrivate Rule = "private"
	// RuleLinkLocal refuses link-local addresses.
	RuleLinkLocal Rule = "link-local"
	// RuleShared refuses the shared address space (RFC 6598).
	RuleShared Rule = "shared"
	// RuleMulticast refuses multicast addresses.
	RuleMulticast Rule = "multicast"
	// RuleUnspecified refuses the unspecified address.
	RuleUnspecified Rule = "unspecified"
)

// Fixed limits of a run.
const (
	// UserAgent is the one user agent every request sends.
	UserAgent = "wskit-linkcheck/1"
	// MaxConcurrent is the most requests in flight at once.
	MaxConcurrent = 4
	// MaxRedirects is the most redirects followed for one link.
	MaxRedirects = 5
	// MaxBodyBytes is the most bytes read from any response body.
	MaxBodyBytes = 64 << 10
	// DefaultTimeout bounds each request.
	DefaultTimeout = 15 * time.Second
	// DefaultRetryDelay is the wait before the one retry after 429 or 5xx.
	DefaultRetryDelay = 2 * time.Second
)

// Link is one reference link to check.
type Link struct {
	ID  string
	URL string
}

// Result is the verdict for one link.
type Result struct {
	ID string
	// URL is the listed URL with any user information removed.
	URL    string
	Status Status
	// HTTPStatus is the status code of the last response, or 0 when no
	// response arrived.
	HTTPStatus int
	// NewURL is the new location of a moved link.
	NewURL string
	// Rule names the safety rule that made the link broken, if any.
	Rule Rule
	// Reason says in words why the link got its status.
	Reason string
}

// Doer sends one HTTP request. *http.Client satisfies it; the checker
// expects a doer that does not follow redirects, as NewClient's does not.
type Doer interface {
	Do(req *http.Request) (*http.Response, error)
}

// Checker checks links through a Doer.
type Checker struct {
	doer       Doer
	timeout    time.Duration
	retryDelay time.Duration
}

// New returns a checker that sends requests through d.
func New(d Doer) *Checker {
	return &Checker{doer: d, timeout: DefaultTimeout, retryDelay: DefaultRetryDelay}
}

// Check checks every link and returns one result per link, sorted by ID and
// then URL. At most MaxConcurrent requests are in flight at once. When ctx
// ends before the run finishes, Check stops and returns ctx's error and no
// results.
func (c *Checker) Check(ctx context.Context, links []Link) ([]Result, error) {
	results := make([]Result, len(links))
	slots := make(chan struct{}, MaxConcurrent)
	var wg sync.WaitGroup
	for i, link := range links {
		if ctx.Err() != nil {
			break
		}
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		wg.Go(func() {
			defer func() { <-slots }()
			results[i] = c.checkLink(ctx, link)
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("link check stopped: %w", err)
	}
	slices.SortStableFunc(results, func(a, b Result) int {
		return cmp.Or(cmp.Compare(a.ID, b.ID), cmp.Compare(a.URL, b.URL))
	})
	return results, nil
}

// checkLink follows one link to its verdict.
func (c *Checker) checkLink(ctx context.Context, link Link) Result {
	res := Result{ID: link.ID, URL: withoutUserinfo(link.URL)}
	if link.ID == "" {
		return res.invalid("the link has no ID")
	}
	current, reason := parseLink(link.URL)
	if reason != "" {
		return res.invalid(reason)
	}
	if rule := hostRule(current.Hostname()); rule != RuleNone {
		return res.unsafe(0, rule, "the link's host is refused")
	}

	// Requests never carry a fragment. The fragment is kept apart and passed
	// on through each redirect that names none (RFC 9110, section 10.2.2), so
	// that a moved link's new URL keeps the reference it points at.
	fragment := url.URL{Fragment: current.Fragment, RawFragment: current.RawFragment}
	current.Fragment, current.RawFragment = "", ""

	// leading stays true while every response so far was a permanent
	// redirect: only then has the link itself moved.
	leading := true
	firstStatus := 0
	for hop := 0; ; hop++ {
		resp, err := c.fetch(ctx, current)
		if err != nil {
			// A response that came before the failure, such as a 503 before
			// a failed retry, is still the last one received.
			if resp.status != 0 {
				res.HTTPStatus = resp.status
			}
			return res.failed(err)
		}
		res.HTTPStatus = resp.status
		if firstStatus == 0 {
			firstStatus = resp.status
		}

		if !isRedirect(resp.status) {
			return res.final(resp.status, firstStatus)
		}
		if resp.location == "" {
			return res.broken(fmt.Sprintf("redirect %d without a Location header", resp.status))
		}
		// The parse error is left out of the reason: it quotes the location,
		// which may carry credentials.
		next, err := current.Parse(resp.location)
		if err != nil {
			return res.broken(fmt.Sprintf("redirect %d to an unparseable location", resp.status))
		}
		// Any "#" in the Location header names a fragment (including an empty
		// one, which clears any inherited fragment; RFC 9110, sections 10.2.2
		// and 17.11).
		if strings.Contains(resp.location, "#") {
			fragment = url.URL{Fragment: next.Fragment, RawFragment: next.RawFragment}
		}
		next.Fragment, next.RawFragment = "", ""
		switch next.Scheme {
		case schemeHTTPS:
		case schemeHTTP:
			return res.unsafe(resp.status, RulePlainHTTP, fmt.Sprintf("redirect %d to plain http", resp.status))
		default:
			return res.unsafe(resp.status, RuleOtherScheme, fmt.Sprintf("redirect %d to %q, which is not https", resp.status, next.Scheme))
		}
		if next.User != nil {
			return res.broken(fmt.Sprintf("redirect %d to a URL with credentials", resp.status))
		}
		if next.Hostname() == "" || next.Opaque != "" {
			return res.broken(fmt.Sprintf("redirect %d to a URL with no host", resp.status))
		}
		if rule := hostRule(next.Hostname()); rule != RuleNone {
			return res.unsafe(resp.status, rule, fmt.Sprintf("redirect %d to a refused host", resp.status))
		}
		if hop == MaxRedirects {
			return res.broken(fmt.Sprintf("more than %d redirects", MaxRedirects))
		}
		if leading && isPermanent(resp.status) {
			moved := *next
			moved.Fragment, moved.RawFragment = fragment.Fragment, fragment.RawFragment
			res.NewURL = moved.String()
		} else {
			leading = false
		}
		current = next
	}
}

const (
	schemeHTTPS = "https"
	schemeHTTP  = "http"
)

// parseLink parses a listed URL and returns a reason when it is not usable.
// The parse error is left out of the reason: it quotes the URL, which may
// carry credentials.
func parseLink(raw string) (*url.URL, string) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, "cannot parse the URL"
	}
	switch {
	case u.Scheme != schemeHTTPS:
		return nil, "not an https URL"
	case u.User != nil:
		return nil, "the URL carries credentials"
	case u.Hostname() == "":
		return nil, "the URL has no host"
	}
	return u, ""
}

// withoutUserinfo returns raw with any user information removed, so that a
// result never repeats a credential. That covers the authority form
// (scheme://userinfo@host) and the opaque form (scheme:userinfo@host), which
// parses with the credential in its opaque part. A string that does not
// parse loses everything up to the last "@" of its authority, or of its
// opaque part before any query or fragment.
func withoutUserinfo(raw string) string {
	if u, err := url.Parse(raw); err == nil {
		switch {
		case u.User != nil:
			u.User = nil
			return u.String()
		case strings.Contains(u.Opaque, "@"):
			u.Opaque = afterLastAt(u.Opaque, "")
			return u.String()
		}
		return raw
	}
	colon := strings.Index(raw, ":")
	slashes := strings.Index(raw, "//")
	if slashes >= 0 && (colon < 0 || slashes <= colon+1) {
		head, rest := raw[:slashes+2], raw[slashes+2:]
		return head + afterLastAt(rest, "/?#")
	}
	if colon < 0 {
		return raw
	}
	head, rest := raw[:colon+1], raw[colon+1:]
	return head + afterLastAt(rest, "?#")
}

// afterLastAt returns s without everything up to and including its last "@"
// before the first of stops, or s unchanged when that part has no "@".
func afterLastAt(s, stops string) string {
	end := strings.IndexAny(s, stops)
	if end < 0 {
		end = len(s)
	}
	return s[strings.LastIndex(s[:end], "@")+1:]
}

func isRedirect(status int) bool {
	switch status {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	}
	return false
}

func isPermanent(status int) bool {
	return status == http.StatusMovedPermanently || status == http.StatusPermanentRedirect
}

// statusBotRefused is a non-standard status some sites send to automated
// clients.
const statusBotRefused = 999

func isRefusal(status int) bool {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests, statusBotRefused:
		return true
	}
	return false
}

func shouldRetry(status int) bool {
	return status == http.StatusTooManyRequests || status >= http.StatusInternalServerError && status <= 599
}

func (r Result) invalid(reason string) Result {
	r.Status, r.Reason = StatusInvalid, reason
	return r
}

func (r Result) broken(reason string) Result {
	r.Status, r.NewURL, r.Reason = StatusBroken, "", reason
	return r
}

func (r Result) unsafe(status int, rule Rule, reason string) Result {
	r = r.broken(fmt.Sprintf("%s (rule: %s)", reason, rule))
	r.HTTPStatus, r.Rule = status, rule
	return r
}

// failed turns a request error into a broken verdict. It keeps the status of
// the last response received, if any.
func (r Result) failed(err error) Result {
	if ue, ok := errors.AsType[*UnsafeAddressError](err); ok {
		return r.unsafe(r.HTTPStatus, ue.Rule, "connection refused to "+ue.Addr.String())
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return r.broken("request timed out")
	}
	return r.broken("request failed: " + redactError(err))
}

// requestError pairs a failed request's method and redacted URL (without
// userinfo, query or fragment) with its underlying error.
type requestError struct {
	method string
	url    string
	err    error
}

func (e *requestError) Error() string {
	return fmt.Sprintf("%s %s: %s", e.method, e.url, redactError(e.err))
}

func (e *requestError) Unwrap() error { return e.err }

// redactURL returns u without userinfo, query parameters or fragment so
// error reasons never echo credentials or sensitive redirect parameters.
func redactURL(u *url.URL) string {
	if u == nil {
		return ""
	}
	clean := *u
	clean.User = nil
	if strings.Contains(clean.Opaque, "@") {
		clean.Opaque = afterLastAt(clean.Opaque, "")
	}
	clean.RawQuery = ""
	clean.ForceQuery = false
	clean.Fragment = ""
	clean.RawFragment = ""
	return clean.String()
}

const (
	reasonUnparseableLocation = "unparseable redirect location"
	reasonMalformedHeader     = "malformed response header"
	reasonMalformedResponse   = "malformed HTTP response"
	reasonHeaderTimeout       = "timeout awaiting response headers"
	headerKeyword             = "header"
)

// redactError turns a request or transport error into a diagnostic message
// that omits URLs, credentials, raw Location headers and malformed response
// lines or header values.
func redactError(err error) string {
	if err == nil {
		return ""
	}
	if re, ok := errors.AsType[*requestError](err); ok {
		return re.Error()
	}
	for {
		ue, ok := errors.AsType[*url.Error](err)
		if !ok {
			break
		}
		if ue.Err == nil {
			return "request error"
		}
		err = ue.Err
	}
	if pe, ok := errors.AsType[textproto.ProtocolError](err); ok {
		if strings.Contains(strings.ToLower(string(pe)), headerKeyword) {
			return reasonMalformedHeader
		}
		return reasonMalformedResponse
	}
	msg := err.Error()
	lower := strings.ToLower(msg)
	switch {
	case strings.Contains(lower, "failed to parse location header"):
		return reasonUnparseableLocation
	case strings.Contains(lower, reasonHeaderTimeout):
		return reasonHeaderTimeout
	case strings.Contains(lower, "header list too large"),
		strings.Contains(lower, "response header list larger"):
		return "response headers too large"
	case strings.Contains(lower, headerKeyword),
		strings.Contains(lower, "invalid trailer"),
		strings.Contains(lower, "bad trailer"),
		strings.Contains(lower, "bad content-length"),
		strings.Contains(lower, "invalid empty content-length"):
		return reasonMalformedHeader
	case strings.Contains(lower, "malformed http "),
		strings.ContainsAny(msg, "\r\n"):
		return reasonMalformedResponse
	case strings.Contains(lower, "http/1.x transport connection broken"):
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return "unexpected EOF"
		}
		return reasonMalformedResponse
	case containsSensitiveHeaderText(lower):
		return reasonMalformedHeader
	}
	return redactErrorText(msg)
}

func containsSensitiveHeaderText(lower string) bool {
	for _, marker := range []string{
		"authorization:",
		"proxy-authorization:",
		"set-cookie:",
		"cookie:",
		"location:",
		"bearer ",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// redactRawURL removes userinfo, query parameters and fragments from a raw
// URL string, even when the string fails strict url.Parse.
func redactRawURL(raw string) string {
	if u, err := url.Parse(raw); err == nil {
		return redactURL(u)
	}
	clean := withoutUserinfo(raw)
	if cut := strings.IndexAny(clean, "?#"); cut >= 0 {
		clean = clean[:cut]
	}
	return clean
}

// redactErrorText redacts embedded URLs (userinfo, query and fragment) and
// credential tokens from free-form transport error text.
func redactErrorText(msg string) string {
	fields := strings.Fields(msg)
	changed := false
	for i, field := range fields {
		redacted := redactErrorToken(field)
		if redacted != field {
			fields[i] = redacted
			changed = true
		}
	}
	if !changed {
		return msg
	}
	return strings.Join(fields, " ")
}

func redactErrorToken(tok string) string {
	const (
		leadChars  = `"'([<`
		trailChars = `"')]>,;:`
	)
	start := 0
	for start < len(tok) && strings.ContainsRune(leadChars, rune(tok[start])) {
		start++
	}
	end := len(tok)
	for end > start && strings.ContainsRune(trailChars, rune(tok[end-1])) {
		end--
	}
	if start >= end {
		return tok
	}
	core := tok[start:end]
	if sep := strings.Index(core, "://"); sep >= 0 {
		schemeStart := sep
		for schemeStart > 0 && isSchemeChar(core[schemeStart-1]) {
			schemeStart--
		}
		return tok[:start] + core[:schemeStart] + redactRawURL(core[schemeStart:]) + tok[end:]
	}
	if hasOpaqueURLPrefix(core) {
		return tok[:start] + redactRawURL(core) + tok[end:]
	}
	if at := strings.LastIndex(core, "@"); at >= 0 && strings.Contains(core[:at], ":") {
		return tok[:start] + core[at+1:] + tok[end:]
	}
	return tok
}

func isSchemeChar(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.'
}

func hasOpaqueURLPrefix(s string) bool {
	colon := strings.IndexByte(s, ':')
	if colon <= 0 {
		return false
	}
	for i := range colon {
		c := s[i]
		isAlpha := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
		isExtra := i > 0 && isSchemeChar(c)
		if !isAlpha && !isExtra {
			return false
		}
	}
	rest := s[colon+1:]
	return strings.Contains(rest, "@") || strings.Contains(rest, "?") || strings.Contains(rest, "#")
}

type statusObserverKey struct{}

// statusObserver records the last HTTP response status observed by NewClient's
// transport for a request, so a wrapped *http.Client that drops a redirect
// response on a malformed Location header still reports that status.
type statusObserver struct {
	mu   sync.Mutex
	code int
}

func (o *statusObserver) record(code int) {
	if code <= 0 {
		return
	}
	o.mu.Lock()
	o.code = code
	o.mu.Unlock()
}

func (o *statusObserver) status() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.code
}

func withStatusObserver(ctx context.Context, obs *statusObserver) context.Context {
	return context.WithValue(ctx, statusObserverKey{}, obs)
}

func recordObservedStatus(ctx context.Context, code int) {
	if obs, ok := ctx.Value(statusObserverKey{}).(*statusObserver); ok && obs != nil {
		obs.record(code)
	}
}

// final turns the last, non-redirect status into a verdict.
func (r Result) final(status, first int) Result {
	switch {
	case status >= 200 && status <= 299:
		if r.NewURL != "" {
			r.Status = StatusMoved
			r.Reason = fmt.Sprintf("permanent redirect %d; the new URL answers %d", first, status)
			return r
		}
		r.Status = StatusOK
		if first != status {
			r.Reason = fmt.Sprintf("redirect %d; the target answers %d", first, status)
		} else {
			r.Reason = fmt.Sprintf("answers %d", status)
		}
		return r
	case isRefusal(status):
		r.Status, r.NewURL = StatusRefused, ""
		r.Reason = fmt.Sprintf("answers %d: the site refuses automated clients", status)
		return r
	}
	return r.broken(fmt.Sprintf("answers %d", status))
}

// response is what the checker keeps of one response.
type response struct {
	status   int
	location string
}

// fetch sends HEAD, and GET only when HEAD is not allowed, each with one
// retry after 429 or 5xx. With an error it returns the status of the last
// response received, or 0 when none arrived.
func (c *Checker) fetch(ctx context.Context, u *url.URL) (response, error) {
	head, err := c.retrying(ctx, http.MethodHead, u)
	if err != nil || head.status != http.StatusMethodNotAllowed && head.status != http.StatusNotImplemented {
		return head, err
	}
	get, err := c.retrying(ctx, http.MethodGet, u)
	if err != nil && get.status == 0 {
		get.status = head.status
	}
	return get, err
}

// retrying sends one request and, after 429 or 5xx, one retry. With an error
// it returns the status of the last response received, or 0 when none
// arrived.
func (c *Checker) retrying(ctx context.Context, method string, u *url.URL) (response, error) {
	first, err := c.send(ctx, method, u)
	if err != nil || !shouldRetry(first.status) {
		return first, err
	}
	timer := time.NewTimer(c.retryDelay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return response{status: first.status}, fmt.Errorf("waiting to retry: %w", ctx.Err())
	case <-timer.C:
	}
	second, err := c.send(ctx, method, u)
	if err != nil {
		if second.status != 0 {
			return response{status: second.status}, err
		}
		return response{status: first.status}, err
	}
	return second, nil
}

// send sends one request with its own timeout and reads at most
// MaxBodyBytes of the body. With an error it keeps the response's status code
// when the doer returned both a response and an error.
func (c *Checker) send(ctx context.Context, method string, u *url.URL) (response, error) {
	if err := ctx.Err(); err != nil {
		return response{}, fmt.Errorf("before %s: %w", method, err)
	}
	timeout := c.timeout
	if hc, ok := c.doer.(*http.Client); ok && hc.Timeout > 0 && (timeout <= 0 || hc.Timeout < timeout) {
		timeout = hc.Timeout
	}
	obs := &statusObserver{}
	reqCtx, cancel := context.WithTimeout(withStatusObserver(ctx, obs), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, method, u.String(), http.NoBody)
	if err != nil {
		return response{}, fmt.Errorf("build %s request: %w", method, err)
	}
	req.Header = http.Header{"User-Agent": {UserAgent}, "Accept": {"*/*"}}
	resp, err := c.doSingle(req)
	if err != nil {
		var status int
		if resp != nil {
			status = resp.StatusCode
			if resp.Body != nil {
				_ = resp.Body.Close()
			}
		} else {
			status = obs.status()
		}
		return response{status: status}, &requestError{method: method, url: redactURL(u), err: err}
	}
	if resp == nil {
		return response{}, &requestError{method: method, url: redactURL(u), err: errors.New("empty response")}
	}
	if resp.Body != nil {
		defer func() { _ = resp.Body.Close() }()
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, MaxBodyBytes))
	}
	return response{status: resp.StatusCode, location: resp.Header.Get("Location")}, nil
}

// doSingle sends one HTTP hop. For *http.Client it calls the underlying
// RoundTripper directly so net/http.Client.Do does not parse Location headers
// ahead of CheckRedirect (which discards the redirect status and quotes raw
// Location values in its error), follow redirects, or attach cookies.
func (c *Checker) doSingle(req *http.Request) (*http.Response, error) {
	hc, ok := c.doer.(*http.Client)
	if !ok {
		return c.doer.Do(req)
	}
	rt := hc.Transport
	if rt == nil {
		rt = http.DefaultTransport
	}
	return rt.RoundTrip(req) //nolint:wrapcheck // caller wraps in requestError
}
