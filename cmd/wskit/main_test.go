package main

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/version"
)

func TestRunVersion(t *testing.T) {
	t.Parallel()

	var out, errOut bytes.Buffer
	code := run(context.Background(), []string{"version"}, strings.NewReader(""), &out, &errOut)
	if code != contract.ExitDone {
		t.Fatalf("exit code = %d, want %d (stderr=%q)", code, contract.ExitDone, errOut.String())
	}
	if got, want := out.String(), version.String()+"\n"; got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}
}

func TestRunExitCodes(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		args     []string
		wantCode contract.ExitCode
	}{
		{name: "help", args: []string{"--help"}, wantCode: contract.ExitDone},
		{name: "preview plan", args: []string{"plan", "--platform", "ubuntu-24.04"}, wantCode: contract.ExitDone},
		{name: "removed scope flag", args: []string{"setup", "--scope", "packages"}, wantCode: contract.ExitRefused},
		{name: "invalid stage value", args: []string{"setup", "--stage", "nonexistent"}, wantCode: contract.ExitRefused},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var out, errOut bytes.Buffer
			got := run(context.Background(), tc.args, strings.NewReader(""), &out, &errOut)
			if got != tc.wantCode {
				t.Errorf("run(%v) exit code = %d, want %d (stdout=%q stderr=%q)",
					tc.args, got, tc.wantCode, out.String(), errOut.String())
			}
		})
	}
}

// The finished program has the undo of indexing on the shared path, which wants
// an administrator.
func TestRunIndexingRevertWiring(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("an administrator would open the journal of this machine")
	}
	for _, args := range [][]string{
		{"indexing", "revert"},
		{"indexing", "revert", "--apply", "--approve-plan", "000000000000"},
	} {
		var out, errOut bytes.Buffer
		code := run(t.Context(), args, strings.NewReader(""), &out, &errOut)
		if code != contract.ExitPersonMustAct || !strings.Contains(errOut.String(), "this needs an administrator") {
			t.Errorf("run(%v) = %d, want %d (stderr=%q)", args, code, contract.ExitPersonMustAct, errOut.String())
		}
	}
}
