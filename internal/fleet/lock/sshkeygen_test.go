package lock

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// testToolEnv is the environment the test helpers give ssh-keygen when they
// make keys and signatures.
var testToolEnv = []string{"PATH=/usr/bin:/bin", "LC_ALL=C"}

// requireSSHKeygen returns the absolute path of ssh-keygen, or skips the test
// and says so when it is missing.
func requireSSHKeygen(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("ssh-keygen")
	if err != nil {
		t.Skipf("SKIP real ssh-keygen: not found on PATH (%v); the real-verifier test did not run", err)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

// runTool runs ssh-keygen for a test helper and fails the test on error.
func runTool(t *testing.T, keygen string, args ...string) {
	t.Helper()
	cmd := exec.Command(keygen, args...) // #nosec G204 -- test helper; keygen is the resolved ssh-keygen
	cmd.Env = testToolEnv
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen %v: %v\n%s", args, err, out)
	}
}

// testKey is an ed25519 key generated in t.TempDir() at run time.
type testKey struct {
	private string
	signer  string // the allowed_signers line for the wskit-release principal
}

func newTestKey(t *testing.T, keygen, name string) testKey {
	t.Helper()
	priv := filepath.Join(t.TempDir(), name)
	runTool(t, keygen, "-q", "-t", "ed25519", "-N", "", "-C", name, "-f", priv)
	fields := strings.Fields(readFile(t, priv+".pub"))
	if len(fields) < 2 {
		t.Fatalf("unexpected public key line %q", fields)
	}
	return testKey{private: priv, signer: SignerIdentity + " " + fields[0] + " " + fields[1] + "\n"}
}

// signFile signs path with key under namespace and returns the signature.
func signFile(t *testing.T, keygen string, key testKey, namespace, path string) []byte {
	t.Helper()
	sig := path + ".sig"
	_ = os.Remove(sig)
	runTool(t, keygen, "-Y", "sign", "-f", key.private, "-n", namespace, path)
	b, err := os.ReadFile(sig) // #nosec G304 -- test path under t.TempDir
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// AC-6: the command is ssh-keygen by absolute path, with the documented
// arguments, the reduced environment and the message on standard input.
func TestSSHKeygenCommandShape(t *testing.T) {
	keygen := requireSSHKeygen(t)
	v, err := NewSSHKeygenVerifier(0)
	if err != nil {
		t.Fatalf("NewSSHKeygenVerifier() = %v", err)
	}
	if v.Path() != keygen || !filepath.IsAbs(v.Path()) {
		t.Fatalf("verifier path = %q, want the absolute %q", v.Path(), keygen)
	}
	req := VerifyRequest{
		AllowedSigners: []byte(placeholderSigner),
		Identity:       SignerIdentity,
		Namespace:      "wskit-release-v1.0.0-alpha.2",
		Signature:      []byte("sig"),
		Message:        []byte("message bytes\n"),
	}
	cmd := v.command(context.Background(), "/work/allowed_signers", "/work/SHA256SUMS.sig", req)
	if cmd.Path != keygen {
		t.Fatalf("cmd.Path = %q, want %q", cmd.Path, keygen)
	}
	wantArgs := []string{keygen, "-Y", "verify", "-f", "/work/allowed_signers", "-I", "wskit-release",
		"-n", "wskit-release-v1.0.0-alpha.2", "-s", "/work/SHA256SUMS.sig"}
	if !slices.Equal(cmd.Args, wantArgs) {
		t.Fatalf("cmd.Args = %q, want %q", cmd.Args, wantArgs)
	}
	wantEnv := []string{"PATH=" + verifierPath, "LC_ALL=C"}
	if !slices.Equal(cmd.Env, wantEnv) {
		t.Fatalf("cmd.Env = %q, want %q", cmd.Env, wantEnv)
	}
	if cmd.Stdin == nil {
		t.Fatal("cmd.Stdin is nil, want the message")
	}
	stdin, err := io.ReadAll(cmd.Stdin)
	if err != nil || string(stdin) != "message bytes\n" {
		t.Fatalf("cmd.Stdin = %q, %v", stdin, err)
	}
	if v.timeout != defaultVerifyTimeout {
		t.Fatalf("default timeout = %v, want %v", v.timeout, defaultVerifyTimeout)
	}
}

func TestSSHKeygenVerifierRefusesRelativePath(t *testing.T) {
	for _, path := range []string{"ssh-keygen", "./ssh-keygen", ""} {
		if _, err := newSSHKeygenVerifierAt(path, time.Second); !errors.Is(err, ErrVerifierUnavailable) {
			t.Fatalf("newSSHKeygenVerifierAt(%q) = %v, want %v", path, err, ErrVerifierUnavailable)
		}
	}
}

// AC-6: the real ssh-keygen verifies a good signature and refuses the wrong
// namespace, the wrong key and a changed SHA256SUMS.
func TestSSHKeygenVerifierReal(t *testing.T) {
	keygen := requireSSHKeygen(t)
	t.Logf("real ssh-keygen: %s", keygen)
	release := newTestKey(t, keygen, "release")
	other := newTestKey(t, keygen, "other")
	sumsPath := filepath.Join(t.TempDir(), SumsFileName)
	sums := sumsFor("1.0.0-alpha.2")
	writeFile(t, sumsPath, sums)
	const namespace = "wskit-release-v1.0.0-alpha.2"
	goodSig := signFile(t, keygen, release, namespace, sumsPath)

	v, err := NewSSHKeygenVerifier(30 * time.Second)
	if err != nil {
		t.Fatalf("NewSSHKeygenVerifier() = %v", err)
	}
	good := VerifyRequest{
		AllowedSigners: []byte(release.signer),
		Identity:       SignerIdentity,
		Namespace:      namespace,
		Signature:      goodSig,
		Message:        []byte(sums),
	}
	if err := v.Verify(context.Background(), good); err != nil {
		t.Fatalf("Verify(good) = %v", err)
	}

	wrongNamespace := good
	wrongNamespace.Signature = signFile(t, keygen, release, "wskit-release-v1.0.0-alpha.1", sumsPath)
	otherKey := good
	otherKey.Signature = signFile(t, keygen, other, namespace, sumsPath)
	otherSigner := good
	otherSigner.AllowedSigners = []byte(other.signer)
	changed := good
	changed.Message = []byte(strings.Replace(sums, "wskit-linux-amd64", "wskit-linux-arm64", 1))
	askedNamespace := good
	askedNamespace.Namespace = "wskit-release-v1.0.0-alpha.3"

	for name, req := range map[string]VerifyRequest{
		"signed under another namespace":   wrongNamespace,
		"verified under another namespace": askedNamespace,
		"signed by another key":            otherKey,
		"fleet pins another key":           otherSigner,
		"changed SHA256SUMS":               changed,
	} {
		t.Run(name, func(t *testing.T) {
			if err := v.Verify(context.Background(), req); !errors.Is(err, ErrSignature) {
				t.Fatalf("Verify() = %v, want %v", err, ErrSignature)
			}
		})
	}

	t.Run("expired context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := v.Verify(ctx, good); err == nil {
			t.Fatal("Verify() with a cancelled context succeeded")
		}
	})
}
