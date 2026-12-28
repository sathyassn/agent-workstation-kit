package main

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/cli"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/safetytimer/sysjob"
	"github.com/sathyassn/agent-workstation-kit/internal/units/baseline"
	"github.com/sathyassn/agent-workstation-kit/internal/units/indexing"
	"github.com/sathyassn/agent-workstation-kit/internal/units/power"
	"github.com/sathyassn/agent-workstation-kit/internal/units/vpn"
)

func labLayout(t *testing.T) rootLayout {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	top := filepath.Join(dir, "kit")
	return rootLayout{
		top: top, state: filepath.Join(top, "state"), run: filepath.Join(top, "run"),
		backups: filepath.Join(top, "backups"), public: filepath.Join(top, "public"), timer: filepath.Join(top, "safety-timer"),
	}
}

func TestPrepareCreatesTheKitFolders(t *testing.T) {
	t.Parallel()
	l := labLayout(t)
	// An earlier version made the top folder readable for the administrator only.
	if err := os.Mkdir(l.top, 0o700); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := l.prepare(); err != nil {
			t.Fatal(err)
		}
		for path, want := range map[string]fs.FileMode{
			l.top: 0o755, l.state: 0o700, l.run: 0o700, l.backups: 0o700, l.public: 0o755, l.timer: 0o700,
		} {
			info, err := os.Lstat(path)
			if err != nil || !info.IsDir() || info.Mode().Perm() != want {
				t.Errorf("%s: %v, %v, want a folder with mode %v", path, info, err, want)
			}
		}
	}
}

func TestFreshCreatesNothing(t *testing.T) {
	t.Parallel()
	l := labLayout(t)
	if fresh, err := l.fresh(); err != nil || !fresh {
		t.Errorf("before the first change: %t, %v, want fresh", fresh, err)
	}
	if _, err := os.Lstat(l.top); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a folder was made: %v", err)
	}
	if err := os.Mkdir(l.top, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := l.prepare(); err != nil {
		t.Fatal(err)
	}
	if fresh, err := l.fresh(); err != nil || fresh {
		t.Errorf("with a journal folder: %t, %v, want not fresh", fresh, err)
	}
}

type labCollector struct{}

func (labCollector) Collect(context.Context, contract.Inputs) (contract.StateView, error) {
	return contract.StateView{Hostname: contract.HostnameView{Static: "lab-host"}}, nil
}

func (labCollector) AlreadyManaged(context.Context) (bool, []string, error) { return false, nil, nil }

// A restart or a setup that stopped halfway leaves only some of the folders. plan,
// verify and status answer then too, and they create and change nothing.
func TestReadCommandsLeaveAPartialSetupAlone(t *testing.T) {
	t.Parallel()
	for name, folders := range map[string]func(l rootLayout) []string{
		"journal only": func(l rootLayout) []string { return []string{l.top, l.state} },
		"after a restart": func(l rootLayout) []string {
			return []string{l.top, l.state, l.backups, l.public}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := labLayout(t)
			for _, f := range folders(l) { // not the modes that prepare sets
				if err := os.Mkdir(f, 0o750); err != nil {
					t.Fatal(err)
				}
			}
			part := cli.NewBaselinePart(func() (baseline.Options, error) {
				host, err := baseline.NewOSHost("")
				return baseline.Options{
					Scope: contract.ScopeRoot, BaselinePath: l.baselineRecord(), PublicReceiptPath: l.baselineReceipt(),
					Collector: labCollector{}, Host: host,
				}, err
			})
			part.Inputs = func(context.Context, string) (contract.Inputs, error) {
				return contract.Inputs{Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"}}, nil
			}
			open := func(step folderStep) func(context.Context, engine.RootUnit) (*engine.Engine, error) {
				return func(_ context.Context, u engine.RootUnit) (*engine.Engine, error) { return openLayout(l, u, step, nil) }
			}
			parts := cli.RootParts{Open: open(prepareFolder), OpenToRead: open(checkFolder), Fresh: l.fresh, OS: "linux"}
			parts.Parts = map[contract.UnitID]cli.RootPart{contract.UnitBaseline: part}
			before := tree(t, filepath.Dir(l.top))
			for purpose, text := range map[cli.RootPurpose]string{
				cli.RootPlan: "create", cli.RootVerify: "is missing", cli.RootStatus: "This machine has no baseline.",
			} {
				step, err := parts.ResolveStep(t.Context(), cli.RootSelection{Units: []contract.UnitID{contract.UnitBaseline}, Purpose: purpose})
				if err != nil || step == nil || !strings.Contains(step.Report.Text, text) {
					t.Errorf("%s = %+v, %v, want %q", purpose, step, err, text)
				}
			}
			// plan asks the safety timer too, and here it has never run.
			if o, err := l.timerOptionsToRead(); o != nil || err != nil {
				t.Errorf("the options of the safety timer = %+v, %v, want none", o, err)
			}
			if after := tree(t, filepath.Dir(l.top)); after != before {
				t.Errorf("the read commands changed\n%s\nto\n%s", before, after)
			}
		})
	}
}

// tree lists everything below dir with its mode.
func tree(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	if err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err == nil {
			b.WriteString(info.Mode().String() + " " + path + "\n")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestPrepareRefusesAFolderThatOthersControl(t *testing.T) {
	t.Parallel()
	t.Run("link", func(t *testing.T) {
		t.Parallel()
		l := labLayout(t)
		elsewhere := t.TempDir()
		if err := os.Mkdir(l.top, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(elsewhere, l.state); err != nil {
			t.Fatal(err)
		}
		if err := l.prepare(); !errors.Is(err, platform.ErrUnsafeDir) {
			t.Fatalf("err = %v, want ErrUnsafeDir", err)
		}
	})
	t.Run("writable for all", func(t *testing.T) {
		t.Parallel()
		l := labLayout(t)
		if err := os.Mkdir(l.top, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(l.top, 0o777); err != nil { //nolint:gosec // the test needs an unsafe folder
			t.Fatal(err)
		}
		if err := l.prepare(); !errors.Is(err, platform.ErrUnsafeDir) {
			t.Fatalf("err = %v, want ErrUnsafeDir", err)
		}
		if _, err := os.Lstat(l.state); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("a folder was created in an unsafe one: %v", err)
		}
	})
}

type labPart struct {
	engine.RootUnit
	provider contract.StateProvider
}

func (p labPart) Provider() contract.StateProvider { return p.provider }

type labProvider struct{ contract.StateProvider }

func (labProvider) Name() contract.StateProviderName { return contract.ProviderHostname }

func TestRootEngineOptionsFitEveryPart(t *testing.T) {
	t.Parallel()
	l := labLayout(t)
	table := platformtest.NewProcessTable("boot")
	cont, inspector := platformtest.NewContainment(table), table.Inspector(table.Spawn())
	for name, tc := range map[string]struct {
		part engine.RootUnit
		want contract.StateProviderName
	}{
		"files only":         {struct{ engine.RootUnit }{}, ""},
		"without a provider": {labPart{}, ""},
		"with a provider":    {labPart{provider: labProvider{}}, contract.ProviderHostname},
		"indexing":           {indexing.New(indexing.Options{Root: t.TempDir()}), contract.ProviderIndexing},
		"power":              {power.New(power.Options{Root: t.TempDir()}), contract.ProviderPower},
	} {
		o := rootEngineOptions(l, tc.part, cont, inspector)
		if o.Scope != contract.ScopeRoot || o.JournalDir != l.state || o.PublicExportDir != l.public ||
			o.HostLock != filepath.Join(l.run, "privileged-setup.lock") || o.Containment == nil || o.Inspector == nil {
			t.Errorf("%s: options = %+v", name, o)
		}
		if tc.want == "" && len(o.Providers) != 0 {
			t.Errorf("%s: providers = %v, want none", name, o.Providers)
		}
		if tc.want != "" && (len(o.Providers) != 1 || o.Providers[tc.want] == nil) {
			t.Errorf("%s: providers = %v, want %s", name, o.Providers, tc.want)
		}
	}
}

func TestAPartOfFilesAndSettingsBringsItsProvidersAndItsReload(t *testing.T) {
	t.Parallel()
	u, err := managed.New(managed.Options{
		Unit: contract.UnitFirewall, Providers: []contract.StateProvider{labProvider{}},
		Want: func(context.Context, contract.Inputs) (managed.Want, error) { return managed.Want{}, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	table := platformtest.NewProcessTable("boot")
	o := rootEngineOptions(labLayout(t), u, platformtest.NewContainment(table), table.Inspector(table.Spawn()))
	if o.Providers[contract.ProviderHostname] == nil || len(o.Validators) != 1 {
		t.Errorf("options = %+v", o)
	}
}

func TestHostLayoutKeepsOneJournal(t *testing.T) {
	t.Parallel()
	l, ok := hostRootLayout()
	if !ok {
		t.Skip("no administrator parts on this platform")
	}
	if l.state != filepath.Join(l.top, "state") || l.public != filepath.Join(l.top, "public") {
		t.Errorf("layout = %+v", l)
	}
	if filepath.Base(l.baselineRecord()) != engine.BaselineRecordFile || filepath.Dir(l.baselineReceipt()) != l.public {
		t.Errorf("record %s, receipt %s", l.baselineRecord(), l.baselineReceipt())
	}
	// Without the folder, packages-user could never see that the baseline is there.
	if got := hostOptions(nil, nil, nil).PublicDir; got != l.public {
		t.Errorf("the commands look for the receipt in %q, not in %q", got, l.public)
	}
	for id, part := range rootParts().Parts {
		u, err := part.New()
		if err != nil {
			t.Errorf("%s is not usable on this platform: %v", id, err)
			continue
		}
		if _, withUndo := u.(engine.RootRevertUnit); u.ID() != id || !withUndo {
			t.Errorf("%s is connected to %s, with an undo: %t", id, u.ID(), withUndo)
		}
	}
}

// The real entry point, without administrator rights: nothing may change.
func TestRunAdministratorPartsWithoutRights(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("this test needs an account without administrator rights")
	}
	for _, tc := range []struct {
		args []string
		code contract.ExitCode
		text string
	}{
		{[]string{"baseline", "apply"}, contract.ExitPersonMustAct, "this needs an administrator"},
		{[]string{"baseline", "apply", "--apply", "--approve-plan", "000000000000"}, contract.ExitPersonMustAct, "this needs an administrator"},
		{[]string{"baseline", "revert"}, contract.ExitPersonMustAct, "this needs an administrator"},
		{[]string{"baseline", "plan"}, contract.ExitPersonMustAct, "this needs an administrator"},
		{[]string{"power", "apply"}, contract.ExitPersonMustAct, "this needs an administrator"},
		{[]string{"power", "apply", "--apply", "--approve-plan", "000000000000"}, contract.ExitPersonMustAct, "this needs an administrator"},
		{[]string{"power", "revert"}, contract.ExitPersonMustAct, "this needs an administrator"},
		{[]string{"firewall", "apply"}, contract.ExitPersonMustAct, "this needs an administrator"},
		{[]string{"disarm", "--run", "r-1"}, contract.ExitPersonMustAct, "this needs an administrator"},
		{[]string{"safety-timer-check", "--run", "r-1"}, contract.ExitPersonMustAct, "this needs an administrator"},
		{[]string{"safety-timer-check"}, contract.ExitRefused, "only the job of the system calls this"},
		{[]string{"vpn", "apply"}, contract.ExitPersonMustAct, "this needs an administrator"},
		{[]string{"vpn-refresh", "x"}, contract.ExitRefused, "only the job of the system calls this"},
		{[]string{"accounts", "apply"}, contract.ExitPersonMustAct, "this needs an administrator"},
		{[]string{"restore-points", "mark-stable"}, contract.ExitPersonMustAct, "this needs an administrator"},
		{[]string{"restore-points", "mark-stable", "--apply"}, contract.ExitPersonMustAct, "this needs an administrator"},
		{[]string{"revert", "--to", "stable"}, contract.ExitPersonMustAct, "this needs an administrator"},
	} {
		var out, stderr bytes.Buffer
		var code contract.ExitCode
		if tc.args[0] == sysjob.CheckCommand || tc.args[0] == vpn.RefreshCommand {
			code = run(t.Context(), tc.args, strings.NewReader(""), &out, &stderr)
		} else {
			code = runWithOptions(t.Context(), tc.args, withoutTerminal(&out, &stderr))
		}
		if code != tc.code || !strings.Contains(out.String()+stderr.String(), tc.text) {
			t.Errorf("wskit %v = %d %q, want %d with %q", tc.args, code, out.String()+stderr.String(), tc.code, tc.text)
		}
	}
	if _, err := openRootEngine(context.Background(), nil, nil); !errors.Is(err, engine.ErrRootApprovalRequired) {
		t.Errorf("openRootEngine = %v, want ErrRootApprovalRequired", err)
	}
}

func withoutTerminal(out, stderr *bytes.Buffer) cli.Options {
	o := hostOptions(strings.NewReader(""), out, stderr)
	o.Getenv = func(string) string { return "" }
	return o
}
