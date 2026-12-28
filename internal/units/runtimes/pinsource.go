package runtimes

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

// Where Node.js publishes the checksums of a release: beside its archives.
const (
	schemeHTTPS       = "https"
	nodeSourceHost    = "nodejs.org"
	nodeChecksumFile  = "SHASUMS256.txt"
	checksumTimeout   = 30 * time.Second
	maxChecksumsBytes = 1 << 20
)

// errOtherHost stops a redirect away from the source of a pin.
var errOtherHost = errors.New("the source redirects to another address")

// NodePinChecker returns a PinChecker that reads the published checksum list of
// the pinned Node.js release and compares every archive of the pin with it. It
// downloads only that list. A nil transport is the default one.
//
// It knows no other source, so it refuses a pin of another runtime or host.
func NodePinChecker(transport http.RoundTripper) PinChecker {
	client := &http.Client{
		Transport: transport,
		Timeout:   checksumTimeout,
		CheckRedirect: func(req *http.Request, _ []*http.Request) error {
			if req.URL.Scheme != schemeHTTPS || req.URL.Host != nodeSourceHost {
				return errOtherHost
			}
			return nil
		},
	}
	return func(ctx context.Context, pin RuntimePin) error {
		lists := map[string]map[string]string{}
		for _, a := range sortedArtifacts(pin.Platforms) {
			u, err := url.Parse(a.URL)
			if err != nil || pin.Name != ToolNode || u.Scheme != schemeHTTPS || u.Host != nodeSourceHost {
				return fmt.Errorf("%w: this version can check only Node.js from %s, not %s", ErrPinUnavailable, nodeSourceHost, a.URL)
			}
			archive := path.Base(u.Path)
			u.Path = path.Join(path.Dir(u.Path), nodeChecksumFile)
			list, ok := lists[u.String()]
			if !ok {
				if list, err = readChecksums(ctx, client, u.String()); err != nil {
					return fmt.Errorf("%w: read %s: %w", ErrPinUnavailable, u, err)
				}
				lists[u.String()] = list
			}
			switch sum, ok := list[archive]; {
			case !ok:
				return fmt.Errorf("%w: %s does not list %s", ErrPinUnavailable, u, archive)
			case sum != a.SHA256:
				return fmt.Errorf("%w: %s lists another checksum for %s", ErrChecksumMismatch, u, archive)
			}
		}
		return nil
	}
}

// readChecksums reads a list with one checksum and one file name on each line.
func readChecksums(ctx context.Context, client *http.Client, address string) (map[string]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, fmt.Errorf("prepare the request: %w", err)
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("send the request: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the source answers %s", res.Status)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxChecksumsBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read the answer: %w", err)
	}
	if len(body) > maxChecksumsBytes {
		return nil, fmt.Errorf("%w: the list is larger than %d bytes", ErrFileTooLarge, maxChecksumsBytes)
	}
	list := map[string]string{}
	lines := bufio.NewScanner(strings.NewReader(string(body)))
	for lines.Scan() {
		if fields := strings.Fields(lines.Text()); len(fields) == 2 {
			list[fields[1]] = fields[0]
		}
	}
	if err := lines.Err(); err != nil {
		return nil, fmt.Errorf("read the list: %w", err)
	}
	return list, nil
}
