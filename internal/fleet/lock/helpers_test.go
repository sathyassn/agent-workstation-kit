package lock

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// testBinary is the release binary the tests plan for.
const testBinary = "wskit-darwin-arm64"

// placeholderSigner is a well-formed signer line whose key is not a real key.
// Only the fake verifier sees it.
const placeholderSigner = "wskit-release ssh-ed25519 AAAAplaceholdernotakey test\n"

// callLog records, in order, the steps the planner traces and the calls the
// fake verifier receives.
type callLog struct {
	mu    sync.Mutex
	steps []string
}

func (l *callLog) add(step string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.steps = append(l.steps, step)
}

func (l *callLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.steps...)
}

func (l *callLog) has(step string) bool {
	for _, s := range l.all() {
		if s == step {
			return true
		}
	}
	return false
}

func (l *callLog) index(step string) int {
	for i, s := range l.all() {
		if s == step {
			return i
		}
	}
	return -1
}

// fakeVerifier stands in for ssh-keygen. It records each call in the shared
// call log and returns err.
type fakeVerifier struct {
	calls *callLog
	err   error

	mu  sync.Mutex
	got []VerifyRequest
}

const stepFakeVerify = "fake-verify"

func (f *fakeVerifier) Verify(_ context.Context, req VerifyRequest) error {
	f.calls.add(stepFakeVerify)
	f.mu.Lock()
	f.got = append(f.got, req)
	f.mu.Unlock()
	return f.err
}

func (f *fakeVerifier) requests() []VerifyRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]VerifyRequest(nil), f.got...)
}

// newTracedPlanner returns a planner whose steps and verifier calls go to one
// call log.
func newTracedPlanner(verifyErr error) (*Planner, *fakeVerifier, *callLog) {
	calls := &callLog{}
	fv := &fakeVerifier{calls: calls, err: verifyErr}
	p := &Planner{Verifier: fv}
	p.trace = calls.add
	return p, fv, calls
}

// fixture is a fleet root and a release folder on t.TempDir().
type fixture struct {
	fleet   string
	release string
	version string
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path) // #nosec G304 -- test path under t.TempDir
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func sumHex(content string) string {
	s := sha256.Sum256([]byte(content))
	return hex.EncodeToString(s[:])
}

// sumsFor returns a well-formed SHA256SUMS for the three release binaries as
// newFixture writes them.
func sumsFor(version string) string {
	var b strings.Builder
	for _, name := range []string{"wskit-darwin-arm64", "wskit-linux-amd64", "wskit-linux-arm64"} {
		b.WriteString(sumHex(binaryContent(name, version)))
		b.WriteString("  ")
		b.WriteString(name)
		b.WriteString("\n")
	}
	return b.String()
}

func binaryContent(name, version string) string {
	return "binary " + name + " " + version + "\n"
}

// newFixture writes a fleet pinned to from and a release folder for to with
// all three binaries, a matching SHA256SUMS and a placeholder signature. The
// fleet pins placeholderSigner.
func newFixture(t *testing.T, from, to string) fixture {
	t.Helper()
	f := fixture{fleet: t.TempDir(), release: t.TempDir(), version: to}
	writeFile(t, filepath.Join(f.fleet, LockFileName), from+"\n")
	writeFile(t, filepath.Join(f.fleet, SignersPath), placeholderSigner)
	for _, name := range []string{"wskit-darwin-arm64", "wskit-linux-amd64", "wskit-linux-arm64"} {
		writeFile(t, filepath.Join(f.release, name), binaryContent(name, to))
	}
	writeFile(t, filepath.Join(f.release, SumsFileName), sumsFor(to))
	writeFile(t, filepath.Join(f.release, SignatureFileName), "placeholder signature\n")
	return f
}

func (f fixture) request() Request {
	return Request{FleetRoot: f.fleet, ReleaseDir: f.release, Version: f.version, Binary: testBinary}
}

func (f fixture) lockContent(t *testing.T) string {
	t.Helper()
	return readFile(t, filepath.Join(f.fleet, LockFileName))
}

// fleetEntries lists the names in the fleet root, so a test can prove no
// temp file was left behind.
func fleetEntries(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}
