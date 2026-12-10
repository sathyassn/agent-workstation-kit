package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/cli"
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
		{name: "valid stage unimplemented", args: []string{"setup", "--stage", "packages"}, wantCode: contract.ExitRefused},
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

func TestRunWiresResolveRootStepForRemoteDesktop(t *testing.T) {
	t.Parallel()

	var probeOut, probeErr bytes.Buffer
	opts := defaultOptions(strings.NewReader(""), &probeOut, &probeErr)
	if opts.ResolveRootStep == nil {
		t.Fatal("defaultOptions left ResolveRootStep nil")
	}

	if os.Geteuid() == 0 {
		t.Skip("non-root entry-point admission check requires an unprivileged user")
	}

	cases := []struct {
		name string
		args []string
	}{
		{
			name: "remote-desktop apply routes through staged root approval path",
			args: []string{"--json", "remote-desktop", "apply", "--apply", "--approve-plan", "0123456789ab"},
		},
		{
			name: "setup --unit remote-desktop routes through staged root approval path",
			args: []string{"--json", "setup", "--unit", "remote-desktop", "--apply", "--approve-plan", "0123456789ab"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var out, errOut bytes.Buffer
			got := run(context.Background(), tc.args, strings.NewReader(""), &out, &errOut)
			if got != contract.ExitPersonMustAct {
				t.Fatalf("run(%v) exit code = %d, want %d (stdout=%q stderr=%q)",
					tc.args, got, contract.ExitPersonMustAct, out.String(), errOut.String())
			}
			var cliErr contract.CLIError
			if err := json.Unmarshal(out.Bytes(), &cliErr); err != nil {
				t.Fatalf("unmarshal CLIError JSON: %v (raw=%q)", err, out.String())
			}
			if cliErr.Code != contract.ExitPersonMustAct || cliErr.Class != string(cli.ClassPersonMustAct) {
				t.Fatalf("unexpected CLIError: %+v", cliErr)
			}
			if !strings.Contains(cliErr.Message, "root privileges required") {
				t.Fatalf("expected Engine.ApplyRoot refusal message naming root privileges, got %q", cliErr.Message)
			}
		})
	}
}
