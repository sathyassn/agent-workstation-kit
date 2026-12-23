package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/cli"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/engine/enginetest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/indexing"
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

type mainFakeIndexingRunner struct{}

func (mainFakeIndexingRunner) Run(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	if len(spec.Argv) == 0 {
		return platform.ExecResult{}, platform.ErrCommandEmpty
	}
	switch filepath.Base(spec.Argv[0]) {
	case "diskutil":
		if len(spec.Argv) >= 4 && spec.Argv[1] == "apfs" && spec.Argv[2] == "list" {
			return platform.ExecResult{ExitCode: 0, Stdout: `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>Containers</key><array><dict>
<key>ContainerReference</key><string>disk3</string>
<key>Volumes</key><array>
<dict><key>DeviceIdentifier</key><string>disk3s1</string><key>APFSVolumeUUID</key><string>00000000-0000-0000-0000-000000000001</string><key>Name</key><string>Macintosh HD</string><key>Roles</key><array><string>System</string></array></dict>
<dict><key>DeviceIdentifier</key><string>disk3s5</string><key>APFSVolumeUUID</key><string>00000000-0000-0000-0000-000000000002</string><key>Name</key><string>Data</string><key>MountPoint</key><string>/System/Volumes/Data</string><key>Roles</key><array><string>Data</string></array></dict>
</array></dict></array></dict></plist>`}, nil
		}
		if len(spec.Argv) >= 4 && spec.Argv[1] == "info" && spec.Argv[2] == "-plist" {
			switch spec.Argv[3] {
			case "/":
				return platform.ExecResult{ExitCode: 0, Stdout: `<plist version="1.0"><dict><key>DeviceIdentifier</key><string>disk3s1s1</string><key>ParentWholeDisk</key><string>disk3</string><key>MountPoint</key><string>/</string></dict></plist>`}, nil
			case "/System/Volumes/Data":
				return platform.ExecResult{ExitCode: 0, Stdout: `<plist version="1.0"><dict><key>DeviceIdentifier</key><string>disk3s5</string><key>ParentWholeDisk</key><string>disk3</string><key>MountPoint</key><string>/System/Volumes/Data</string></dict></plist>`}, nil
			case "disk3s1":
				return platform.ExecResult{ExitCode: 0, Stdout: `<plist version="1.0"><dict><key>DeviceIdentifier</key><string>disk3s1</string><key>ParentWholeDisk</key><string>disk3</string><key>APFSVolumeUUID</key><string>00000000-0000-0000-0000-000000000001</string></dict></plist>`}, nil
			}
		}
	case "mdfind":
		if len(spec.Argv) >= 4 && spec.Argv[1] == "-onlyin" && strings.HasPrefix(spec.Argv[3], "wskit-spotlight-control-") {
			return platform.ExecResult{ExitCode: 0, Stdout: filepath.Join(spec.Argv[2], spec.Argv[3]+".txt") + "\n"}, nil
		}
		return platform.ExecResult{ExitCode: 0}, nil
	case "mdls":
		return platform.ExecResult{ExitCode: 0, Stdout: "(null)\n"}, nil
	}
	return platform.ExecResult{ExitCode: 1, Stderr: "unexpected"}, nil
}

// H15: Entry-point wiring test covering real run() non-root refusal and
// end-to-end preview staging + approved undo execution through cmd/wskit.
func TestRunIndexingRevertWiring(t *testing.T) {
	t.Parallel()
	if os.Geteuid() != 0 {
		var out, errOut bytes.Buffer
		code := run(t.Context(), []string{"indexing", "revert", "--apply", "--approve-plan", "000000000000"}, strings.NewReader(""), &out, &errOut)
		if code != contract.ExitPersonMustAct {
			t.Fatalf("non-root run(indexing revert --apply) = %d, want %d (stderr=%q)", code, contract.ExitPersonMustAct, errOut.String())
		}
	}

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "root")
	const (
		stateDir = "/private/var/db/agent-workstation-kit/indexing"
		wsDir    = "/srv/work/ws"
		cacheDir = "/private/var/cache/agent-workstation-kit/main-h15"
	)
	for _, d := range []string{stateDir, wsDir, cacheDir, "/private/tmp"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	runner := mainFakeIndexingRunner{}
	idxOpts := indexing.Options{
		Root:                  root,
		StateDir:              stateDir,
		Runner:                runner,
		ControlDir:            "/private/tmp",
		ProbePollAttempts:     1,
		ProbePollInterval:     time.Millisecond,
		WorkspacePollAttempts: 1,
		WorkspacePollInterval: time.Millisecond,
		Owner:                 contract.Owner{UID: os.Geteuid(), GID: os.Getegid()},
	}
	journal := filepath.Join(base, "journal")
	hostLock := filepath.Join(base, "host.lock")
	openRoot := func(_ context.Context, u *indexing.Unit) (*engine.Engine, error) {
		table := platformtest.NewProcessTable("boot-main-h15")
		cont := platformtest.NewContainment(table)
		cont.SetRun(func(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
			res, runErr := runner.Run(ctx, platform.ExecSpec{Argv: spec.Argv, Env: spec.Env, Dir: spec.Dir})
			if spec.Output != nil && res.Stdout != "" {
				_, _ = spec.Output.Write([]byte(res.Stdout))
			}
			if spec.Stderr != nil && res.Stderr != "" {
				_, _ = spec.Stderr.Write([]byte(res.Stderr))
			}
			return contract.CommandResult{ExitCode: res.ExitCode, Duration: res.Duration}, runErr
		})
		return engine.New(engine.Options{
			JournalDir:   journal,
			HostLock:     hostLock,
			Root:         root,
			Scope:        contract.ScopeRoot,
			Inspector:    table.Inspector(table.Spawn()),
			Containment:  cont,
			EffectiveUID: func() int { return 0 },

			PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, base),
			Providers: map[contract.StateProviderName]contract.StateProvider{
				contract.ProviderIndexing: u.Provider(),
			},
		})
	}

	u := indexing.New(idxOpts)
	eng, err := openRoot(t.Context(), u)
	if err != nil {
		t.Fatalf("openRoot: %v", err)
	}
	plan, err := eng.StageRootPlan(t.Context(), u, contract.Inputs{
		Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
		Config: map[contract.ConfigKey]string{
			indexing.KeyWorkspaceDir: wsDir,
			indexing.KeyDevFolders:   wsDir,
			indexing.KeyKitCacheDirs: cacheDir,
		},
	}, "commit-main-h15")
	if err != nil {
		t.Fatalf("StageRootPlan: %v", err)
	}
	if err := eng.ApplyRoot(t.Context(), u, plan, engine.ApprovalPhrase(plan.Digest)); err != nil {
		t.Fatalf("ApplyRoot: %v", err)
	}

	var out, errOut bytes.Buffer
	opts := cli.Options{
		Stdin:                 strings.NewReader(""),
		Stdout:                &out,
		Stderr:                &errOut,
		Getenv:                func(string) string { return "" },
		IndexingOptions:       idxOpts,
		OpenRootEngine:        openRoot,
		ResolveRootRevertStep: cli.NewIndexingRootRevertResolver(openRoot, idxOpts),
	}
	code := runWithOptions(t.Context(), []string{"indexing", "revert", "--json"}, opts)
	if code != contract.ExitDone {
		t.Fatalf("preview exit = %d, want 0 (stderr=%s)", code, errOut.String())
	}
	var prev struct {
		Staged         bool   `json:"staged"`
		PlanDigest     string `json:"plan_digest"`
		ApprovalPhrase string `json:"approval_phrase"`
	}
	if err := json.Unmarshal(out.Bytes(), &prev); err != nil || !prev.Staged || len(prev.ApprovalPhrase) != 12 || prev.PlanDigest == "" {
		t.Fatalf("preview did not return 12-char phrase: out=%s err=%v", out.String(), err)
	}

	out.Reset()
	errOut.Reset()
	code = runWithOptions(t.Context(), []string{"indexing", "revert", "--apply", "--approve-plan", prev.ApprovalPhrase, "--json"}, opts)
	if code != contract.ExitDone {
		t.Fatalf("approved revert exit = %d, want 0 (out=%s stderr=%s)", code, out.String(), errOut.String())
	}
	if _, statErr := os.Lstat(filepath.Join(root, cacheDir, ".noindex")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("marker still present after main entry-point approved undo: %v", statErr)
	}
}
