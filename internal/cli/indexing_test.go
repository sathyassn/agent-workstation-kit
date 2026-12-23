package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/engine/enginetest"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/indexing"
)

type cliFakeSpotlightRunner struct{}

func (cliFakeSpotlightRunner) Run(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	if len(spec.Argv) == 0 {
		return platform.ExecResult{}, platform.ErrCommandEmpty
	}
	base := filepath.Base(spec.Argv[0])
	switch base {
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
		if len(spec.Argv) >= 4 && spec.Argv[1] == "-onlyin" {
			dir, token := spec.Argv[2], spec.Argv[3]
			if strings.HasPrefix(token, "wskit-spotlight-control-") {
				return platform.ExecResult{ExitCode: 0, Stdout: filepath.Join(dir, token+".txt") + "\n"}, nil
			}
			return platform.ExecResult{ExitCode: 0}, nil
		}
	case "mdls":
		return platform.ExecResult{ExitCode: 0, Stdout: "(null)\n"}, nil
	}
	return platform.ExecResult{ExitCode: 1, Stderr: "unexpected"}, nil
}

// testSetupTx is a test-only minimal contract.Tx used solely to populate
// fixture receipts when exercising CLI read/preview/refusal commands.
type testSetupTx struct {
	root   string
	runner platform.CommandRunner
}

func (t *testSetupTx) hostPath(p string) string {
	if t.root == "" || strings.HasPrefix(p, t.root) {
		return p
	}
	return filepath.Join(t.root, p)
}

func (t *testSetupTx) WriteFile(_ context.Context, path string, data []byte, perm fs.FileMode, _ contract.Owner) error {
	p := t.hostPath(path)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	return os.WriteFile(p, data, perm)
}

func (*testSetupTx) RenderTemplate(context.Context, string, contract.TemplateID, contract.TemplateVars, fs.FileMode, contract.Owner) error {
	return nil
}
func (*testSetupTx) EnsureBlock(context.Context, string, contract.ManagedBlock) error { return nil }
func (*testSetupTx) RemoveBlock(context.Context, string, contract.BlockID) error      { return nil }
func (t *testSetupTx) Remove(_ context.Context, path string) error {
	err := os.Remove(t.hostPath(path))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
func (*testSetupTx) Package(context.Context, contract.PackageState) error     { return nil }
func (*testSetupTx) Service(context.Context, contract.ServiceState) error     { return nil }
func (*testSetupTx) UserGroup(context.Context, contract.UserGroupState) error { return nil }
func (*testSetupTx) Check(context.Context, contract.CheckSpec) (contract.CheckResult, error) {
	return contract.CheckResult{OK: true}, nil
}
func (*testSetupTx) Emit(contract.Event) {}
func (*testSetupTx) SetState(ctx context.Context, p contract.StateProvider, key contract.StateKey, want contract.State) error {
	return p.Write(ctx, key, want)
}
func (t *testSetupTx) Run(ctx context.Context, c contract.Command) (contract.CommandResult, error) {
	res, err := t.runner.Run(ctx, platform.ExecSpec{Argv: c.Argv, Dir: c.Dir})
	return contract.CommandResult{ExitCode: res.ExitCode, Duration: res.Duration}, err
}

// M2 + B4 + B5 + M4 + EPC-033 AC-4:
//   - `wskit plan --platform macos-26` shows indexing as not available in this version.
//   - `wskit indexing verify` executes the exact emitted Handover.Verify.Argv at the CLI,
//     including for default resolved workspaces and separate non-root accounts without
//     access to root-only state.
//   - `wskit indexing revert` previews by default, refuses unapproved `--apply` with exit 3
//     and zero changes, routes `--apply` through root admission, and never accepts an
//     untrusted `--state-dir` flag.
func TestRegressionM2_IndexingCLIAndPlanReasonSource(t *testing.T) {
	t.Parallel()

	// 1. Plan (plain + JSON) must not offer indexing while its plan and apply are not wired.
	rPlain := execute(t, "plan", "--platform", "macos-26")
	if rPlain.err != nil {
		t.Fatalf("wskit plan --platform macos-26: %v (stderr=%q)", rPlain.err, rPlain.stderr)
	}
	if !strings.Contains(rPlain.stdout, "  indexing skipped. Not available in this version") {
		t.Fatalf("plain plan output does not show indexing as not available:\n%s", rPlain.stdout)
	}

	rJSON := execute(t, "plan", "--platform", "macos-26", "--json")
	if rJSON.err != nil {
		t.Fatalf("wskit plan --platform macos-26 --json: %v", rJSON.err)
	}
	p, err := planner.Decode([]byte(rJSON.stdout))
	if err != nil {
		t.Fatalf("planner.Decode: %v", err)
	}
	foundIdx := false
	for _, u := range p.Units {
		if u.ID == contract.UnitIndexing {
			foundIdx = true
			if u.Outcome == nil || *u.Outcome != contract.OutcomeSkipped || !strings.Contains(u.Reason, "Not available in this version") {
				t.Fatalf("JSON plan offers indexing: %+v", u)
			}
		}
	}
	if !foundIdx {
		t.Fatal("indexing unit missing from macOS plan")
	}

	// 2. `wskit indexing explain --json` and `wskit explain indexing --json` match explain.schema.json.
	explainSchema := compileSchema(t, "explain")
	for _, args := range [][]string{
		{"indexing", "explain", "--json"},
		{"explain", "indexing", "--json"},
		{"explain", "indexing.keep_spotlight", "--json"},
	} {
		r := execute(t, args...)
		if r.err != nil {
			t.Fatalf("wskit %v failed: %v (stderr=%q)", args, r.err, r.stderr)
		}
		validateJSON(t, explainSchema, []byte(r.stdout))
	}

	// 3. Emit a real AC-6 no-volume handover (with HomeDir default resolution!) and
	// execute its exact Verify.Argv through the CLI, including when StateDir is
	// unreadable to the non-root hand-over account (M4).
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const wsDir = "/srv/homes/dev/workspace"
	const cacheDir = "/private/var/cache/agent-workstation-kit/build"
	const stateDir = "/private/var/db/agent-workstation-kit/indexing"
	for _, rel := range []string{wsDir, cacheDir, stateDir, "/private/tmp"} {
		if err := os.MkdirAll(filepath.Join(root, rel), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	idxOpts := indexing.Options{
		Root:                  root,
		StateDir:              stateDir,
		HomeDir:               "/srv/homes/dev",
		ControlDir:            "/private/tmp",
		Runner:                cliFakeSpotlightRunner{},
		ProbePollAttempts:     1,
		ProbePollInterval:     time.Millisecond,
		WorkspacePollAttempts: 1,
		WorkspacePollInterval: time.Millisecond,
		Owner:                 contract.Owner{UID: os.Geteuid(), GID: os.Getegid()},
	}
	u := indexing.New(idxOpts)
	plan, err := u.Plan(t.Context(), contract.Inputs{
		Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
		Config: map[contract.ConfigKey]string{
			indexing.KeyKitCacheDirs: cacheDir,
		},
	})
	if err != nil {
		t.Fatalf("indexing Plan handover: %v", err)
	}
	ho := u.LastReport().Handover
	if ho == nil || len(ho.Verify.Argv) < 5 || ho.Verify.Argv[0] != "wskit" || ho.Verify.Argv[4] != wsDir {
		t.Fatalf("unexpected default handover verify argv: %+v", ho)
	}
	if err := u.Apply(t.Context(), &testSetupTx{root: root, runner: cliFakeSpotlightRunner{}}, plan); err != nil {
		t.Fatalf("indexing Apply handover: %v", err)
	}

	// Run the exact emitted Handover.Verify.Argv[1:] as a separate account that CANNOT read StateDir (0000).
	stateHostDir := filepath.Join(root, stateDir)
	if err := os.Chmod(stateHostDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(stateHostDir, 0o700) }) //nolint:gosec // restore test dir mode

	var out, errOut bytes.Buffer
	verifyArgs := append(append([]string(nil), ho.Verify.Argv[1:]...), "--json")
	if err := Execute(t.Context(), verifyArgs, Options{
		Stdout:          &out,
		Stderr:          &errOut,
		Getenv:          func(string) string { return "" },
		Version:         testVersion,
		IndexingOptions: idxOpts,
	}); err != nil {
		t.Fatalf("emitted Handover.Verify.Argv %v failed for separate account: %v (stdout=%s stderr=%s)", verifyArgs, err, out.String(), errOut.String())
	}
	var verRes contract.Result
	if err := json.Unmarshal(out.Bytes(), &verRes); err != nil || verRes.Outcome != contract.OutcomeVerified {
		t.Fatalf("verify JSON result = %+v (err=%v)", verRes, err)
	}
	if err := os.Chmod(stateHostDir, 0o700); err != nil { //nolint:gosec // restore test dir mode
		t.Fatal(err)
	}

	// 4. `wskit indexing status` succeeds with zero drift.
	out.Reset()
	errOut.Reset()
	if err := Execute(t.Context(), []string{"indexing", "status", "--json"}, Options{
		Stdout:          &out,
		Stderr:          &errOut,
		Getenv:          func(string) string { return "" },
		Version:         testVersion,
		IndexingOptions: idxOpts,
	}); err != nil {
		t.Fatalf("wskit indexing status failed: %v", err)
	}

	// 5. B5: `--state-dir` flag must NOT be accepted on revert, status, or verify.
	for _, args := range [][]string{
		{"indexing", "revert", "--state-dir", "/tmp/untrusted"},
		{"indexing", "status", "--state-dir", "/tmp/untrusted"},
		{"indexing", "verify", "--state-dir", "/tmp/untrusted"},
	} {
		out.Reset()
		errOut.Reset()
		err := Execute(t.Context(), args, Options{
			Stdout:          &out,
			Stderr:          &errOut,
			Getenv:          func(string) string { return "" },
			Version:         testVersion,
			IndexingOptions: idxOpts,
		})
		if ExitCodeFor(err) != contract.ExitRefused {
			t.Fatalf("wskit %v returned exit %d (%v), want exit 2 (unknown flag refused)", args, ExitCodeFor(err), err)
		}
	}

	// 6. B4: `wskit indexing revert` previews by default, and refuses unapproved `--apply`
	// with exit 3 and ZERO changes (marker and receipt remain untouched!).
	out.Reset()
	errOut.Reset()
	if err := Execute(t.Context(), []string{"indexing", "revert", "--json"}, Options{
		Stdout:          &out,
		Stderr:          &errOut,
		Getenv:          func(string) string { return "" },
		Version:         testVersion,
		IndexingOptions: idxOpts,
	}); err != nil {
		t.Fatalf("wskit indexing revert preview failed: %v", err)
	}
	if _, statErr := os.Lstat(filepath.Join(root, cacheDir, ".noindex")); statErr != nil {
		t.Fatalf("revert preview unexpectedly removed .noindex: %v", statErr)
	}

	out.Reset()
	errOut.Reset()
	err = Execute(t.Context(), []string{"indexing", "revert", "--apply", "--json"}, Options{
		Stdout:          &out,
		Stderr:          &errOut,
		Getenv:          func(string) string { return "" },
		Version:         testVersion,
		IndexingOptions: idxOpts,
	})
	if ExitCodeFor(err) != contract.ExitPersonMustAct {
		t.Fatalf("unapproved indexing revert --apply returned exit %d (%v), want exit 3", ExitCodeFor(err), err)
	}
	if _, statErr := os.Lstat(filepath.Join(root, cacheDir, ".noindex")); statErr != nil {
		t.Fatalf("unapproved revert --apply removed .noindex: %v", statErr)
	}

	// 7. B4: When ResolveRootRevertStep is wired under non-root execution,
	// `wskit indexing revert --apply --approve-plan ...` goes through Engine.RevertRoot,
	// records a blocked hand-over in the journal, exits 3, and leaves .noindex untouched.
	if os.Geteuid() != 0 {
		jBase, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		journal := filepath.Join(jBase, "journal")
		table := platformtest.NewProcessTable("boot-cli-rev")
		eng, err := engine.New(engine.Options{
			JournalDir:  journal,
			HostLock:    filepath.Join(jBase, "host.lock"),
			Root:        root,
			Scope:       contract.ScopeRoot,
			Inspector:   table.Inspector(table.Spawn()),
			Containment: platformtest.NewContainment(table),
		})
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		out.Reset()
		errOut.Reset()
		resolverCalls := 0
		err = Execute(t.Context(), []string{"indexing", "revert", "--apply", "--approve-plan", "deadbeef0000", "--json"}, Options{
			Stdout:          &out,
			Stderr:          &errOut,
			Getenv:          func(string) string { return "" },
			Version:         testVersion,
			IndexingOptions: idxOpts,
			ResolveRootRevertStep: func(_ context.Context, sel RootSelection) (*RootRevertStep, error) {
				resolverCalls++
				if len(sel.Units) != 1 || sel.Units[0] != contract.UnitIndexing {
					t.Fatalf("unexpected revert selection: %+v", sel)
				}
				return &RootRevertStep{Engine: eng, Unit: u, Plan: contract.Plan{Unit: contract.UnitIndexing}}, nil
			},
		})
		if ExitCodeFor(err) != contract.ExitPersonMustAct || resolverCalls != 1 {
			t.Fatalf("non-root CLI revert --apply returned exit %d (%v, calls=%d), want exit 3 / calls=1",
				ExitCodeFor(err), err, resolverCalls)
		}
		entries, readErr := os.ReadDir(filepath.Join(journal, "handovers"))
		if readErr != nil || len(entries) != 1 {
			t.Fatalf("blocked root revert hand-over not persisted: entries=%v err=%v", entries, readErr)
		}
		if _, statErr := os.Lstat(filepath.Join(root, cacheDir, ".noindex")); statErr != nil {
			t.Fatalf("non-root revert --apply removed .noindex: %v", statErr)
		}
	}
}

// H15: Previewing `wskit indexing revert` with a root engine must stage the
// revert bundle via StageRootRevert and display its digest and 12-char
// approval phrase, and `wskit indexing revert --apply --approve-plan <phrase>`
// must execute approved undo cleanly to exit 0.
func TestRegressionH15_CLIRevertPreviewStagesDigestAndApprovedApplySucceeds(t *testing.T) {
	t.Parallel()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "root")
	const (
		stateDir = "/private/var/db/agent-workstation-kit/indexing"
		wsDir    = "/srv/work/ws"
		cacheDir = "/private/var/cache/agent-workstation-kit/h15"
	)
	for _, d := range []string{stateDir, wsDir, cacheDir, "/private/tmp"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	runner := cliFakeSpotlightRunner{}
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
		table := platformtest.NewProcessTable("boot-cli-h15")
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

	// Apply once via root engine so a real verified journal receipt + marker exist.
	uApply := indexing.New(idxOpts)
	engApply, err := openRoot(t.Context(), uApply)
	if err != nil {
		t.Fatalf("openRoot: %v", err)
	}
	applyPlan, err := engApply.StageRootPlan(t.Context(), uApply, contract.Inputs{
		Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
		Config: map[contract.ConfigKey]string{
			indexing.KeyWorkspaceDir: wsDir,
			indexing.KeyDevFolders:   wsDir,
			indexing.KeyKitCacheDirs: cacheDir,
		},
	}, "commit-h15-cli")
	if err != nil {
		t.Fatalf("StageRootPlan: %v", err)
	}
	if err := engApply.ApplyRoot(t.Context(), uApply, applyPlan, engine.ApprovalPhrase(applyPlan.Digest)); err != nil {
		t.Fatalf("ApplyRoot: %v", err)
	}

	// 1. Preview stages the revert bundle via StageRootRevert and prints digest + 12-char phrase.
	var out, errOut bytes.Buffer
	opts := Options{
		Stdout:                &out,
		Stderr:                &errOut,
		Getenv:                func(string) string { return "" },
		Version:               testVersion,
		IndexingOptions:       idxOpts,
		OpenRootEngine:        openRoot,
		ResolveRootRevertStep: NewIndexingRootRevertResolver(openRoot, idxOpts),
	}
	if err := Execute(t.Context(), []string{"indexing", "revert", "--json"}, opts); err != nil {
		t.Fatalf("preview indexing revert: %v (stderr=%s)", err, errOut.String())
	}
	var preview struct {
		Staged         bool   `json:"staged"`
		PlanDigest     string `json:"plan_digest"`
		ApprovalPhrase string `json:"approval_phrase"`
	}
	if err := json.Unmarshal(out.Bytes(), &preview); err != nil {
		t.Fatalf("decode revert preview JSON (%s): %v", out.String(), err)
	}
	if !preview.Staged || len(preview.ApprovalPhrase) != 12 || preview.PlanDigest == "" {
		t.Fatalf("H15 regression: revert preview did not stage/display digest or approval phrase: %s", out.String())
	}
	if _, statErr := os.Lstat(filepath.Join(root, cacheDir, ".noindex")); statErr != nil {
		t.Fatalf("preview removed .noindex before approval: %v", statErr)
	}

	// 2. Wrong phrase is refused with exit 3 and leaves state untouched.
	out.Reset()
	errOut.Reset()
	if err := Execute(t.Context(), []string{"indexing", "revert", "--apply", "--approve-plan", "000000000000", "--json"}, opts); ExitCodeFor(err) != contract.ExitPersonMustAct {
		t.Fatalf("wrong phrase returned exit %d (%v), want exit 3", ExitCodeFor(err), err)
	}
	if _, statErr := os.Lstat(filepath.Join(root, cacheDir, ".noindex")); statErr != nil {
		t.Fatalf("wrong phrase removed .noindex: %v", statErr)
	}

	// 2b. H19: Wrong unit command with a valid indexing approval phrase MUST NOT undo indexing.
	out.Reset()
	errOut.Reset()
	if err := Execute(t.Context(), []string{"shell", "revert", "--apply", "--approve-plan", preview.ApprovalPhrase, "--json"}, opts); err == nil {
		t.Fatalf("H19 regression: `shell revert --apply` with indexing phrase succeeded (out=%s)", out.String())
	}
	if _, statErr := os.Lstat(filepath.Join(root, cacheDir, ".noindex")); statErr != nil {
		t.Fatalf("H19 regression: wrong-unit revert removed .noindex: %v", statErr)
	}
	if _, exists, readErr := uApply.ReadFirstReceipt(); readErr != nil || !exists {
		t.Fatalf("H19 regression: wrong-unit revert removed first-apply receipt: exists=%v err=%v", exists, readErr)
	}

	// 3. Approved undo with the staged 12-char phrase succeeds with exit 0 and removes marker + receipt!
	out.Reset()
	errOut.Reset()
	if err := Execute(t.Context(), []string{"indexing", "revert", "--apply", "--approve-plan", preview.ApprovalPhrase, "--json"}, opts); err != nil {
		t.Fatalf("approved indexing revert --apply failed: %v (stderr=%s)", err, errOut.String())
	}
	if _, statErr := os.Lstat(filepath.Join(root, cacheDir, ".noindex")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("kit-created .noindex still present after approved CLI revert: %v", statErr)
	}
	if _, exists, readErr := uApply.ReadFirstReceipt(); readErr != nil || exists {
		t.Fatalf("first-apply receipt still present after approved CLI revert: exists=%v err=%v", exists, readErr)
	}
}

// H14 (fix6): After a completed CLI undo, restoring both indexing state files
// from backup (while leaving the journal intact) must never allow `wskit
// indexing revert` to stage another undo or `wskit indexing revert --apply` to
// replay the previous approval.
func TestRegressionH14_CLIRevertRefusesResurrectedFilesAfterCompletedUndo(t *testing.T) {
	t.Parallel()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "root")
	const (
		stateDir = "/private/var/db/agent-workstation-kit/indexing"
		wsDir    = "/srv/work/ws"
		cacheDir = "/private/var/cache/agent-workstation-kit/h14-cli"
	)
	for _, d := range []string{stateDir, wsDir, cacheDir, "/private/tmp"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	runner := cliFakeSpotlightRunner{}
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
		table := platformtest.NewProcessTable("boot-cli-h14")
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

	// 1. Apply once via root engine.
	uApply := indexing.New(idxOpts)
	engApply, err := openRoot(t.Context(), uApply)
	if err != nil {
		t.Fatalf("openRoot: %v", err)
	}
	applyPlan, err := engApply.StageRootPlan(t.Context(), uApply, contract.Inputs{
		Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
		Config: map[contract.ConfigKey]string{
			indexing.KeyWorkspaceDir: wsDir,
			indexing.KeyDevFolders:   wsDir,
			indexing.KeyKitCacheDirs: cacheDir,
		},
	}, "commit-h14-cli")
	if err != nil {
		t.Fatalf("StageRootPlan: %v", err)
	}
	if err := engApply.ApplyRoot(t.Context(), uApply, applyPlan, engine.ApprovalPhrase(applyPlan.Digest)); err != nil {
		t.Fatalf("ApplyRoot: %v", err)
	}

	// Save both indexing state files before undo.
	firstHost := filepath.Join(root, uApply.FirstReceiptPath())
	msHost := filepath.Join(root, uApply.ManagedStatePath())
	savedFirst, err := os.ReadFile(firstHost) //nolint:gosec // test fixture
	if err != nil {
		t.Fatalf("read first receipt: %v", err)
	}
	savedMS, err := os.ReadFile(msHost) //nolint:gosec // test fixture
	if err != nil {
		t.Fatalf("read managed state: %v", err)
	}

	// 2. Stage and complete undo via CLI.
	var out, errOut bytes.Buffer
	opts := Options{
		Stdout:                &out,
		Stderr:                &errOut,
		Getenv:                func(string) string { return "" },
		Version:               testVersion,
		IndexingOptions:       idxOpts,
		OpenRootEngine:        openRoot,
		ResolveRootRevertStep: NewIndexingRootRevertResolver(openRoot, idxOpts),
	}
	if err := Execute(t.Context(), []string{"indexing", "revert", "--json"}, opts); err != nil {
		t.Fatalf("preview indexing revert: %v (stderr=%s)", err, errOut.String())
	}
	var preview struct {
		Staged         bool   `json:"staged"`
		ApprovalPhrase string `json:"approval_phrase"`
	}
	if err := json.Unmarshal(out.Bytes(), &preview); err != nil {
		t.Fatalf("decode revert preview JSON: %v", err)
	}
	out.Reset()
	errOut.Reset()
	if err := Execute(t.Context(), []string{"indexing", "revert", "--apply", "--approve-plan", preview.ApprovalPhrase, "--json"}, opts); err != nil {
		t.Fatalf("approved indexing revert --apply: %v (stderr=%s)", err, errOut.String())
	}

	// 3. Restore only the two indexing state files from backup, leaving journal intact.
	if err := os.WriteFile(firstHost, savedFirst, 0o600); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	if err := os.WriteFile(msHost, savedMS, 0o600); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}

	// 4. Fresh CLI revert preview must refuse with exit 2 (not stage another undo).
	out.Reset()
	errOut.Reset()
	if err := Execute(t.Context(), []string{"indexing", "revert", "--json"}, opts); ExitCodeFor(err) != contract.ExitRefused {
		t.Fatalf("H14 CLI regression: revert preview after resurrected files returned exit %d (%v, stdout=%s), want exit 2",
			ExitCodeFor(err), err, out.String())
	}

	// 5. Replaying the previous CLI approval phrase must also refuse with exit 2.
	out.Reset()
	errOut.Reset()
	if err := Execute(t.Context(), []string{"indexing", "revert", "--apply", "--approve-plan", preview.ApprovalPhrase, "--json"}, opts); ExitCodeFor(err) != contract.ExitRefused {
		t.Fatalf("H14 CLI regression: replayed revert --apply after resurrected files returned exit %d (%v, stdout=%s), want exit 2",
			ExitCodeFor(err), err, out.String())
	}
}

// Regression: after A -> idempotent reapply B -> CLI undo B -> fresh apply C
// with a fixed unit clock (identical ManagedState bytes), CLI revert preview
// must stage C with an approval phrase and execute undo cleanly.
func TestRegression_CLIRevertPreviewStagesFreshApplyAfterIdempotentReapplyUndo(t *testing.T) {
	t.Parallel()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "root")
	const (
		stateDir = "/private/var/db/agent-workstation-kit/indexing"
		wsDir    = "/srv/work/ws"
		cacheDir = "/private/var/cache/agent-workstation-kit/m1-cli"
	)
	for _, d := range []string{stateDir, wsDir, cacheDir, "/private/tmp"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	fixedUnitTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	runner := cliFakeSpotlightRunner{}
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
		Now:                   func() time.Time { return fixedUnitTime },
	}
	journal := filepath.Join(base, "journal")
	hostLock := filepath.Join(base, "host.lock")
	engNow := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	openRoot := func(_ context.Context, u *indexing.Unit) (*engine.Engine, error) {
		table := platformtest.NewProcessTable("boot-cli-m1")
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
			Now: func() time.Time {
				engNow = engNow.Add(time.Minute)
				return engNow
			},
			Providers: map[contract.StateProviderName]contract.StateProvider{
				contract.ProviderIndexing: u.Provider(),
			},
		})
	}

	applyIn := contract.Inputs{
		Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
		Config: map[contract.ConfigKey]string{
			indexing.KeyWorkspaceDir: wsDir,
			indexing.KeyDevFolders:   wsDir,
			indexing.KeyKitCacheDirs: cacheDir,
		},
	}
	runApply := func(commit string) {
		t.Helper()
		u := indexing.New(idxOpts)
		eng, err := openRoot(t.Context(), u)
		if err != nil {
			t.Fatalf("openRoot(%s): %v", commit, err)
		}
		p, err := eng.StageRootPlan(t.Context(), u, applyIn, commit)
		if err != nil {
			t.Fatalf("StageRootPlan(%s): %v", commit, err)
		}
		if err := eng.ApplyRoot(t.Context(), u, p, engine.ApprovalPhrase(p.Digest)); err != nil {
			t.Fatalf("ApplyRoot(%s): %v", commit, err)
		}
	}

	// 1. Apply A, then idempotent reapply B.
	runApply("commit-cli-m1-a")
	runApply("commit-cli-m1-b")

	// 2. Undo B via CLI preview + apply.
	var out, errOut bytes.Buffer
	opts := Options{
		Stdout:                &out,
		Stderr:                &errOut,
		Getenv:                func(string) string { return "" },
		Version:               testVersion,
		IndexingOptions:       idxOpts,
		OpenRootEngine:        openRoot,
		ResolveRootRevertStep: NewIndexingRootRevertResolver(openRoot, idxOpts),
	}
	if err := Execute(t.Context(), []string{"indexing", "revert", "--json"}, opts); err != nil {
		t.Fatalf("CLI preview revert B: %v (stderr=%s)", err, errOut.String())
	}
	var previewB struct {
		Staged         bool   `json:"staged"`
		ApprovalPhrase string `json:"approval_phrase"`
	}
	if err := json.Unmarshal(out.Bytes(), &previewB); err != nil {
		t.Fatalf("decode previewB: %v", err)
	}
	if !previewB.Staged || previewB.ApprovalPhrase == "" {
		t.Fatalf("expected staged previewB with approval phrase, got %+v", previewB)
	}
	out.Reset()
	errOut.Reset()
	if err := Execute(t.Context(), []string{"indexing", "revert", "--apply", "--approve-plan", previewB.ApprovalPhrase, "--json"}, opts); err != nil {
		t.Fatalf("CLI revert --apply B: %v (stderr=%s)", err, errOut.String())
	}

	// 3. Apply C with the same fixed unit clock (repeating ManagedState bytes).
	runApply("commit-cli-m1-c")

	// 4. CLI revert preview must stage C and provide an approval phrase, and undo must succeed.
	out.Reset()
	errOut.Reset()
	if err := Execute(t.Context(), []string{"indexing", "revert", "--json"}, opts); err != nil {
		t.Fatalf("CLI preview revert C: %v (stderr=%s)", err, errOut.String())
	}
	var previewC struct {
		Staged         bool   `json:"staged"`
		ApprovalPhrase string `json:"approval_phrase"`
	}
	if err := json.Unmarshal(out.Bytes(), &previewC); err != nil {
		t.Fatalf("decode previewC: %v", err)
	}
	if !previewC.Staged || previewC.ApprovalPhrase == "" {
		t.Fatalf("CLI preview for C failed to stage approval phrase: %+v (stdout=%s)", previewC, out.String())
	}
	out.Reset()
	errOut.Reset()
	if err := Execute(t.Context(), []string{"indexing", "revert", "--apply", "--approve-plan", previewC.ApprovalPhrase, "--json"}, opts); err != nil {
		t.Fatalf("CLI revert --apply C: %v (stderr=%s)", err, errOut.String())
	}
}
