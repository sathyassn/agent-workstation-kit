package lock

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// signedRelease writes a release folder for version with all three binaries
// and a SHA256SUMS signed by key under the release namespace.
func signedRelease(t *testing.T, keygen string, key testKey, version string) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"wskit-darwin-arm64", "wskit-linux-amd64", "wskit-linux-arm64"} {
		writeFile(t, filepath.Join(dir, name), binaryContent(name, version))
	}
	sums := filepath.Join(dir, SumsFileName)
	writeFile(t, sums, sumsFor(version))
	signFile(t, keygen, key, NamespacePrefix+"v"+version, sums)
	return dir
}

// AC-7 (journey): a fleet pinned to 1.0.0-alpha.1 moves to a signed
// 1.0.0-alpha.2 through Plan then Apply with the real verifier; a tampered
// SHA256SUMS, another signer and a downgrade each leave kit.lock unchanged.
func TestJourneyVerifiedPinMove(t *testing.T) {
	keygen := requireSSHKeygen(t)
	t.Logf("real ssh-keygen: %s", keygen)
	pinned := newTestKey(t, keygen, "fleet-pinned")
	stranger := newTestKey(t, keygen, "stranger")

	fleet := t.TempDir()
	writeFile(t, filepath.Join(fleet, LockFileName), "1.0.0-alpha.1\n")
	writeFile(t, filepath.Join(fleet, SignersPath), "# release key, reviewed\n"+pinned.signer)
	lockPath := filepath.Join(fleet, LockFileName)

	verifier, err := NewSSHKeygenVerifier(30 * time.Second)
	if err != nil {
		t.Fatalf("NewSSHKeygenVerifier() = %v", err)
	}
	planner := &Planner{Verifier: verifier}
	ctx := context.Background()
	bump := func(release, version string) (*Plan, error) {
		return planner.Plan(ctx, Request{FleetRoot: fleet, ReleaseDir: release, Version: version, Binary: testBinary})
	}

	t.Run("tampered SHA256SUMS", func(t *testing.T) {
		release := signedRelease(t, keygen, pinned, "1.0.0-alpha.2")
		writeFile(t, filepath.Join(release, testBinary), "tampered binary\n")
		sums := sumsFor("1.0.0-alpha.2")
		tampered := sumHex("tampered binary\n") + sums[64:]
		writeFile(t, filepath.Join(release, SumsFileName), tampered)
		if _, err := bump(release, "1.0.0-alpha.2"); !errors.Is(err, ErrSignature) {
			t.Fatalf("Plan(tampered) = %v, want %v", err, ErrSignature)
		}
		if got := readFile(t, lockPath); got != "1.0.0-alpha.1\n" {
			t.Fatalf("kit.lock = %q", got)
		}
	})

	t.Run("signed by another key", func(t *testing.T) {
		release := signedRelease(t, keygen, stranger, "1.0.0-alpha.2")
		writeFile(t, filepath.Join(release, "allowed_signers"), stranger.signer)
		if _, err := bump(release, "1.0.0-alpha.2"); !errors.Is(err, ErrSignature) {
			t.Fatalf("Plan(stranger) = %v, want %v", err, ErrSignature)
		}
		if got := readFile(t, lockPath); got != "1.0.0-alpha.1\n" {
			t.Fatalf("kit.lock = %q", got)
		}
	})

	t.Run("signed for another version", func(t *testing.T) {
		release := signedRelease(t, keygen, pinned, "1.0.0-alpha.3")
		if _, err := bump(release, "1.0.0-alpha.2"); !errors.Is(err, ErrSignature) {
			t.Fatalf("Plan(other tag) = %v, want %v", err, ErrSignature)
		}
		if got := readFile(t, lockPath); got != "1.0.0-alpha.1\n" {
			t.Fatalf("kit.lock = %q", got)
		}
	})

	t.Run("move to 1.0.0-alpha.2", func(t *testing.T) {
		release := signedRelease(t, keygen, pinned, "1.0.0-alpha.2")
		plan, err := bump(release, "1.0.0-alpha.2")
		if err != nil {
			t.Fatalf("Plan() = %v", err)
		}
		if plan.From != "1.0.0-alpha.1" || plan.To != "1.0.0-alpha.2" {
			t.Fatalf("plan = %+v", plan)
		}
		if got := readFile(t, lockPath); got != "1.0.0-alpha.1\n" {
			t.Fatalf("kit.lock = %q after Plan, want it unchanged", got)
		}
		if err := planner.Apply(ctx, plan); err != nil {
			t.Fatalf("Apply() = %v", err)
		}
		if got := readFile(t, lockPath); got != "1.0.0-alpha.2\n" {
			t.Fatalf("kit.lock = %q, want %q", got, "1.0.0-alpha.2\n")
		}
	})

	t.Run("downgrade to 1.0.0-alpha.1", func(t *testing.T) {
		release := signedRelease(t, keygen, pinned, "1.0.0-alpha.1")
		if _, err := bump(release, "1.0.0-alpha.1"); !errors.Is(err, ErrDowngrade) {
			t.Fatalf("Plan(downgrade) = %v, want %v", err, ErrDowngrade)
		}
		if got := readFile(t, lockPath); got != "1.0.0-alpha.2\n" {
			t.Fatalf("kit.lock = %q, want it left at 1.0.0-alpha.2", got)
		}
	})
}
