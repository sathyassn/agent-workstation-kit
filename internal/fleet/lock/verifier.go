package lock

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// SignatureVerifier checks a detached SSH signature over a message. The
// package defines it at the consumer because platform.CommandRunner has no
// standard input, and ssh-keygen -Y verify reads the message from it.
type SignatureVerifier interface {
	// Verify returns nil only when Signature is a valid signature over
	// Message by a key AllowedSigners lists for Identity, made under
	// Namespace.
	Verify(ctx context.Context, req VerifyRequest) error
}

// VerifyRequest is one signature check. It carries the bytes, never paths, so
// what is verified is exactly what the plan read.
type VerifyRequest struct {
	// AllowedSigners is the fleet's allowed_signers file.
	AllowedSigners []byte
	// Identity is the signer identity, -I.
	Identity string
	// Namespace is the signature namespace, -n.
	Namespace string
	// Signature is the SHA256SUMS.sig file.
	Signature []byte
	// Message is the SHA256SUMS file, given on standard input.
	Message []byte
}

const (
	// verifierPath is the PATH ssh-keygen runs with.
	verifierPath = "/usr/bin:/bin:/usr/sbin:/sbin"
	// defaultVerifyTimeout bounds one ssh-keygen run when none is given.
	defaultVerifyTimeout = 30 * time.Second
	// maxToolOutput bounds the ssh-keygen output kept for an error.
	maxToolOutput = 4 << 10
)

// SSHKeygenVerifier runs ssh-keygen -Y verify, the check the release guide
// documents, by absolute path, with an environment of only PATH and
// LC_ALL=C, a timeout, and the message on standard input.
type SSHKeygenVerifier struct {
	path    string
	timeout time.Duration
}

// NewSSHKeygenVerifier resolves ssh-keygen once with exec.LookPath and
// refuses a result that is not an absolute path. A timeout of zero or less
// means 30 seconds.
func NewSSHKeygenVerifier(timeout time.Duration) (*SSHKeygenVerifier, error) {
	path, err := exec.LookPath("ssh-keygen")
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrVerifierUnavailable, err)
	}
	return newSSHKeygenVerifierAt(path, timeout)
}

func newSSHKeygenVerifierAt(path string, timeout time.Duration) (*SSHKeygenVerifier, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("%w: %q is not an absolute path", ErrVerifierUnavailable, path)
	}
	if timeout <= 0 {
		timeout = defaultVerifyTimeout
	}
	return &SSHKeygenVerifier{path: filepath.Clean(path), timeout: timeout}, nil
}

// Path returns the absolute path of the ssh-keygen the verifier runs.
func (v *SSHKeygenVerifier) Path() string { return v.path }

// Verify writes the signer file and the signature to a private temporary
// folder and runs ssh-keygen -Y verify over the message. A non-zero exit is
// ErrSignature.
func (v *SSHKeygenVerifier) Verify(ctx context.Context, req VerifyRequest) error {
	if v == nil || !filepath.IsAbs(v.path) {
		return ErrVerifierUnavailable
	}
	if req.Identity == "" || req.Namespace == "" {
		return fmt.Errorf("%w: a signature check needs an identity and a namespace", ErrInvalidRequest)
	}
	ctx, cancel := context.WithTimeout(ctx, v.timeout)
	defer cancel()

	dir, err := os.MkdirTemp("", "wskit-lock-verify-")
	if err != nil {
		return fmt.Errorf("signature work folder: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	signers := filepath.Join(dir, "allowed_signers")
	if err := os.WriteFile(signers, req.AllowedSigners, 0o600); err != nil {
		return fmt.Errorf("write signer file: %w", err)
	}
	sig := filepath.Join(dir, SignatureFileName)
	if err := os.WriteFile(sig, req.Signature, 0o600); err != nil {
		return fmt.Errorf("write signature: %w", err)
	}

	cmd := v.command(ctx, signers, sig, req)
	out := &cappedBuffer{limit: maxToolOutput}
	cmd.Stdout = out
	cmd.Stderr = out
	runErr := cmd.Run()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("%w: ssh-keygen did not finish: %w", ErrSignature, ctxErr)
	}
	if runErr == nil {
		return nil
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		return fmt.Errorf("%w: ssh-keygen exited %d: %s", ErrSignature, exitErr.ExitCode(), strings.TrimSpace(out.String()))
	}
	return fmt.Errorf("run %s: %w", v.path, runErr)
}

// command builds the ssh-keygen invocation the release guide documents:
// ssh-keygen -Y verify -f <allowed_signers> -I <identity> -n <namespace>
// -s <signature>, with the message on standard input.
func (v *SSHKeygenVerifier) command(ctx context.Context, signersPath, sigPath string, req VerifyRequest) *exec.Cmd {
	// #nosec G204 -- v.path is an absolute path resolved once; the arguments
	// are fixed flags, temporary paths this package made, and the identity
	// and namespace, passed without a shell.
	cmd := exec.CommandContext(ctx, v.path,
		"-Y", "verify",
		"-f", signersPath,
		"-I", req.Identity,
		"-n", req.Namespace,
		"-s", sigPath,
	)
	cmd.Env = []string{"PATH=" + verifierPath, "LC_ALL=C"}
	cmd.Stdin = bytes.NewReader(req.Message)
	cmd.WaitDelay = time.Second
	return cmd
}

// cappedBuffer keeps at most limit bytes and drops the rest.
type cappedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - b.buf.Len(); room > 0 {
		if len(p) > room {
			b.buf.Write(p[:room])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *cappedBuffer) String() string { return b.buf.String() }
