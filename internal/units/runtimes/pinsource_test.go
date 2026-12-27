package runtimes_test

import (
	"errors"
	"io"
	"net/http"
	"path"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/units/runtimes"
)

// answers stands in for the network.
type answers func(*http.Request) (*http.Response, error)

func (a answers) RoundTrip(r *http.Request) (*http.Response, error) { return a(r) }

func answer(status int, body string, header http.Header) *http.Response {
	return &http.Response{StatusCode: status, Status: http.StatusText(status), Header: header, Body: io.NopCloser(strings.NewReader(body))}
}

func TestNodePinChecker(t *testing.T) {
	t.Parallel()
	pin := runtimes.DefaultPinSet().Pins[0]
	var good strings.Builder
	for _, a := range pin.Platforms {
		good.WriteString(a.SHA256 + "  " + path.Base(a.URL) + "\n")
	}
	first := pin.Platforms[0]
	python := pin
	python.Name = runtimes.ToolPython
	elsewhere := pin
	elsewhere.Platforms = []runtimes.PlatformArtifact{{Platform: first.Platform, URL: "https://example.com/node.tar.gz", SHA256: first.SHA256}}

	for name, tc := range map[string]struct {
		pin    runtimes.RuntimePin
		answer *http.Response
		fail   error
		want   error
		calls  int
	}{
		"listed":           {pin: pin, answer: answer(http.StatusOK, good.String(), nil), calls: 1},
		"another checksum": {pin: pin, answer: answer(http.StatusOK, strings.ReplaceAll(good.String(), first.SHA256, strings.Repeat("0", 64)), nil), want: runtimes.ErrChecksumMismatch, calls: 1},
		"not listed":       {pin: pin, answer: answer(http.StatusOK, "", nil), want: runtimes.ErrPinUnavailable, calls: 1},
		"withdrawn":        {pin: pin, answer: answer(http.StatusNotFound, "", nil), want: runtimes.ErrPinUnavailable, calls: 1},
		"no network":       {pin: pin, fail: errors.New("no route"), want: runtimes.ErrPinUnavailable, calls: 1},
		"too large":        {pin: pin, answer: answer(http.StatusOK, strings.Repeat("x", 1<<20+1), nil), want: runtimes.ErrPinUnavailable, calls: 1},
		"redirect away":    {pin: pin, answer: answer(http.StatusFound, "", http.Header{"Location": {"https://example.com/list"}}), want: runtimes.ErrPinUnavailable, calls: 1},
		"another runtime":  {pin: python, want: runtimes.ErrPinUnavailable},
		"another host":     {pin: elsewhere, want: runtimes.ErrPinUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			check := runtimes.NodePinChecker(answers(func(r *http.Request) (*http.Response, error) {
				calls++
				if got := r.URL.String(); got != "https://nodejs.org/dist/v"+tc.pin.Version+"/SHASUMS256.txt" {
					t.Errorf("asked for %s", got)
				}
				if tc.answer != nil {
					tc.answer.Request = r
				}
				return tc.answer, tc.fail
			}))
			if err := check(t.Context(), tc.pin); !errors.Is(err, tc.want) {
				t.Fatalf("check = %v, want %v", err, tc.want)
			}
			if calls != tc.calls {
				t.Fatalf("%d requests, want %d", calls, tc.calls)
			}
		})
	}
}
