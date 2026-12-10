package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/cli"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/remotedesktop"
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

	t.Run("default host run stops in shipped root resolver rather than Engine.Apply", func(t *testing.T) {
		t.Parallel()
		for _, args := range [][]string{
			{"--json", "remote-desktop", "apply", "--apply", "--approve-plan", "0123456789ab"},
			{"--json", "setup", "--unit", "remote-desktop", "--apply", "--approve-plan", "0123456789ab"},
		} {
			var out, errOut bytes.Buffer
			got := run(context.Background(), args, strings.NewReader(""), &out, &errOut)
			if got != contract.ExitPersonMustAct {
				t.Fatalf("run(%v) exit code = %d, want %d (stdout=%q stderr=%q)",
					args, got, contract.ExitPersonMustAct, out.String(), errOut.String())
			}
			var cliErr contract.CLIError
			if err := json.Unmarshal(out.Bytes(), &cliErr); err != nil {
				t.Fatalf("unmarshal CLIError JSON: %v (raw=%q)", err, out.String())
			}
			if cliErr.Code != contract.ExitPersonMustAct || cliErr.Class != string(cli.ClassPersonMustAct) {
				t.Fatalf("unexpected CLIError: %+v", cliErr)
			}
			if !strings.Contains(cliErr.Message, "root privileges required to open root journal") &&
				!strings.Contains(cliErr.Message, "root privileges required for remote-desktop") {
				t.Fatalf("expected shipped root resolver or Engine.ApplyRoot refusal, got %q", cliErr.Message)
			}
		}
	})

	t.Run("shipped entry point resolves staged plan digest and enters Engine.ApplyRoot", func(t *testing.T) {
		t.Parallel()
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		root := filepath.Join(dir, "root")
		paths := remotedesktop.DefaultLinuxPaths()
		for _, p := range []string{paths.ServerCfg, paths.NodeCfg, paths.SnapshotFile} {
			if err := os.MkdirAll(filepath.Join(root, filepath.Dir(filepath.Clean(p))), 0o750); err != nil {
				t.Fatal(err)
			}
		}
		origServer := []byte("CreateDisplay 1\n#EnableLockScreen 0\n")
		if err := os.WriteFile(filepath.Join(root, filepath.Clean(paths.ServerCfg)), origServer, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, filepath.Clean(paths.NodeCfg)), []byte("#EnableScreenBlanking 0\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		journal := filepath.Join(dir, "journal")
		const phrase = "0123456789ab"
		const fullDigest = contract.Digest(phrase + "cdef0123456789abcdef0123456789abcdef0123456789abcdef")
		if err := os.MkdirAll(filepath.Join(journal, "root-plans"), 0o700); err != nil {
			t.Fatal(err)
		}
		stagedBundle, err := json.Marshal(struct {
			Plan contract.Plan `json:"plan"`
		}{
			Plan: contract.Plan{
				ID:     "plan-remote-desktop-staged",
				Unit:   contract.UnitRemoteDesktop,
				Digest: fullDigest,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(journal, "root-plans", string(fullDigest)+".json"), stagedBundle, 0o600); err != nil {
			t.Fatal(err)
		}

		table := platformtest.NewProcessTable("boot-main-rd")
		baseOpts := cli.Options{
			Stdin: strings.NewReader(""),
			Getenv: func(k string) string {
				if k == "WSKIT_PROFILE" {
					return "work"
				}
				return ""
			},
			RemoteDesktop: &cli.RemoteDesktopOptions{
				UnitOptions: remotedesktop.Options{
					Platform: remotedesktop.PlatformLinux,
					Root:     root,
				},
				JournalDir:  journal,
				HostLock:    filepath.Join(dir, "host.lock"),
				Root:        root,
				Scope:       contract.ScopeRoot,
				Inspector:   table.Inspector(table.Spawn()),
				Containment: platformtest.NewContainment(table),
			},
		}

		for _, args := range [][]string{
			{"--json", "remote-desktop", "apply", "--apply", "--approve-plan", phrase},
			{"--json", "setup", "--unit", "remote-desktop", "--apply", "--approve-plan", phrase},
		} {
			var out, errOut bytes.Buffer
			opts := baseOpts
			opts.Stdout = &out
			opts.Stderr = &errOut
			// Leave ResolveRootStep nil so runWithOptions wires DefaultRootStepResolver.
			got := runWithOptions(context.Background(), args, opts)
			if got != contract.ExitPersonMustAct {
				t.Fatalf("runWithOptions(%v) exit code = %d, want %d (stdout=%q stderr=%q)",
					args, got, contract.ExitPersonMustAct, out.String(), errOut.String())
			}
			var cliErr contract.CLIError
			if err := json.Unmarshal(out.Bytes(), &cliErr); err != nil {
				t.Fatalf("unmarshal CLIError JSON: %v (raw=%q)", err, out.String())
			}
			if cliErr.Code != contract.ExitPersonMustAct || cliErr.Class != string(cli.ClassPersonMustAct) {
				t.Fatalf("unexpected CLIError: %+v", cliErr)
			}
			if strings.Contains(cliErr.Message, "open root journal") {
				t.Fatalf("hit early root-journal error instead of Engine.ApplyRoot: %q", cliErr.Message)
			}
			if !strings.Contains(cliErr.Message, "root privileges required for remote-desktop") {
				t.Fatalf("expected Engine.ApplyRoot refusal message, got %q", cliErr.Message)
			}
		}

		// Persisted hand-overs carrying the resolved 64-char digest prove
		// DefaultRootStepResolver -> Engine.FindRootPlan -> Engine.ApplyRoot ran.
		handoverDir := filepath.Join(journal, "handovers")
		entries, err := os.ReadDir(handoverDir)
		if err != nil || len(entries) != 2 {
			t.Fatalf("expected 2 Engine.ApplyRoot hand-over records, got %d (%v)", len(entries), err)
		}
		for _, entry := range entries {
			raw, err := os.ReadFile(filepath.Join(handoverDir, entry.Name())) //nolint:gosec // test temp journal
			if err != nil {
				t.Fatal(err)
			}
			var rec struct {
				Status     contract.HandoverStatus `json:"status"`
				Unit       contract.UnitID         `json:"unit"`
				PlanDigest contract.Digest         `json:"plan_digest"`
				Reason     string                  `json:"reason"`
			}
			if err := json.Unmarshal(raw, &rec); err != nil {
				t.Fatalf("decode handover %s: %v", entry.Name(), err)
			}
			if rec.Status != contract.HandoverBlocked || rec.Unit != contract.UnitRemoteDesktop ||
				rec.PlanDigest != fullDigest || rec.Reason != "root privileges required" {
				t.Fatalf("unexpected handover record %s: %+v", entry.Name(), rec)
			}
		}
	})
}
