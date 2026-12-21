package main

import (
	"bytes"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/orcaseat"
)

const fakeOrca = "/srv/agent/.config/orca/linux-orca-cli-shim/orca"

// recorder stands in for the resolver and execve.
type recorder struct {
	resolved bool
	execPath string
	argv     []string
	env      []string
	execErr  error
}

func (r *recorder) resolve() (string, error) {
	r.resolved = true
	return fakeOrca, nil
}

func (r *recorder) exec(path string, argv, env []string) error {
	r.execPath, r.argv, r.env = path, argv, env
	return r.execErr
}

func TestRunExecsAllowedCallsLiterally(t *testing.T) {
	body := `done; $(touch /tmp/pwned) | "quoted" 'x' ` + "`id`"
	argv := []string{"orca-seat-cli", "orchestration", "send", "--to", "run:abc", "--body", body, "--body-file", "-"}
	env := []string{"HOME=/home/agent", "LD_PRELOAD=/tmp/x.so", "ORCA_CLI_COMMAND=/tmp/evil",
		"ORCA_PAIRING_CODE=p", "DYLD_INSERT_LIBRARIES=/tmp/x", "PATH=.:/usr/bin"}
	r := &recorder{}
	var stderr bytes.Buffer
	code := run(argv, env, &stderr, r.resolve, r.exec)
	if code != contract.ExitDone || stderr.Len() != 0 {
		t.Fatalf("code %d, stderr %q", code, stderr.String())
	}
	if r.execPath != fakeOrca {
		t.Fatalf("exec path %q", r.execPath)
	}
	want := append([]string{fakeOrca}, argv[1:]...)
	if !slices.Equal(r.argv, want) {
		t.Fatalf("argv = %q, want %q", r.argv, want)
	}
	if !slices.Equal(r.env, []string{"HOME=/home/agent", "PATH=/usr/bin"}) {
		t.Fatalf("env = %q", r.env)
	}
}

func TestRunRefusesBeforeLookingForOrca(t *testing.T) {
	cases := [][]string{
		{"orca-seat-cli"},
		{"orca-seat-cli", "terminal", "close", "--terminal", "term_1"},
		{"orca-seat-cli", "orchestration", "worker-start", "--spec", "x"},
		{"orca-seat-cli", "bot", "send"},
		{"orca-seat-cli", "--pairing-code", "p", "orchestration", "check"},
		{"orca-seat-cli", "orchestration", "reply", "--body-file", "/etc/passwd"},
		{"orca-seat-cli", "orchestration", "reply", "--body", "--pairing-code"},
		{"orca-seat-cli", "terminal", "send", "--text", "a\x00b"},
		{"orca-seat-cli", "terminal", "create", "--command", "sh"},
	}
	for _, argv := range cases {
		r := &recorder{}
		var stderr bytes.Buffer
		code := run(argv, nil, &stderr, r.resolve, r.exec)
		if code != contract.ExitRefused {
			t.Errorf("%q: code %d, want %d", argv, code, contract.ExitRefused)
		}
		if r.resolved || r.execPath != "" {
			t.Errorf("%q: looked up or ran Orca after a refusal", argv)
		}
		msg := stderr.String()
		if !strings.HasPrefix(msg, "orca-seat-cli: refused: ") || strings.Count(msg, "\n") != 2 {
			t.Errorf("%q: stderr %q", argv, msg)
		}
	}
}

func TestRunWithoutTrustedOrcaAsksAPerson(t *testing.T) {
	var stderr bytes.Buffer
	code := run([]string{"orca-seat-cli", "terminal", "read", "--terminal", "term_1"}, nil, &stderr,
		func() (string, error) { return "", orcaseat.ErrNoTrustedCLI },
		func(string, []string, []string) error { t.Fatal("exec without a CLI"); return nil })
	if code != contract.ExitPersonMustAct || !strings.Contains(stderr.String(), "no trusted Orca CLI") {
		t.Fatalf("code %d, stderr %q", code, stderr.String())
	}
}

func TestRunReportsExecFailure(t *testing.T) {
	r := &recorder{execErr: errors.New("exec format error")}
	var stderr bytes.Buffer
	code := run([]string{"orca-seat-cli", "orchestration", "check"}, nil, &stderr, r.resolve, r.exec)
	if code != contract.ExitFailed || !strings.Contains(stderr.String(), "exec format error") {
		t.Fatalf("code %d, stderr %q", code, stderr.String())
	}
}

// The install unit recognises its own copies by the marker, so every build
// of this command must carry it. The test binary links this package's code.
func TestBinaryCarriesManagedMarker(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(self) //nolint:gosec // the running test binary
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte(orcaseat.Marker)) {
		t.Fatal("the binary lacks orcaseat.Marker")
	}
}
