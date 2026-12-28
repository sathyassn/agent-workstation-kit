package orca_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/units/orca"
	"github.com/sathyassn/agent-workstation-kit/internal/units/orca/orcatest"
)

const (
	version = "1.2.3"
	uid     = 501
)

var errMadeUp = errors.New("made-up failure")

type account struct {
	t     *testing.T
	home  string
	state string
	tools *orcatest.Tools
}

func newAccount(t *testing.T) *account {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	a := &account{t: t, home: filepath.Join(root, "home"), state: filepath.Join(root, "state"), tools: &orcatest.Tools{Archive: version}}
	must(t, os.Mkdir(a.home, 0o700))
	return a
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (a *account) options() orca.Options {
	id := uid
	return orca.Options{
		Home: a.home, StateDir: a.state, OS: "darwin", Arch: "arm64", Topology: contract.TopologySeparate,
		Version: version, SHA256: a.tools.SHA256(), UID: &id,
		SystemFolder: filepath.Join(filepath.Dir(a.home), "shared"), Tools: a.tools,
	}
}

func (a *account) unit(change func(*orca.Options)) *orca.Unit {
	a.t.Helper()
	o := a.options()
	if change != nil {
		change(&o)
	}
	u, err := orca.New(o)
	must(a.t, err)
	return u
}

func (a *account) write(path, text string, mode fs.FileMode) string {
	a.t.Helper()
	path = filepath.Join(a.home, path)
	must(a.t, os.MkdirAll(filepath.Dir(path), 0o700))
	must(a.t, os.WriteFile(path, []byte(text), mode))
	must(a.t, os.Chmod(path, mode))
	return path
}

func (a *account) plan(u *orca.Unit) contract.Plan {
	a.t.Helper()
	p, err := u.Plan(a.t.Context(), contract.Inputs{})
	must(a.t, err)
	return p
}

// actions maps the base name of each planned target to its action.
func actions(p contract.Plan) map[string]contract.ChangeAction {
	m := map[string]contract.ChangeAction{}
	for _, ch := range p.Changes {
		m[filepath.Base(ch.Target)] = ch.Action
	}
	return m
}

func absent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%s exists (err %v)", path, err)
	}
}

func TestNewRefusesBadRequests(t *testing.T) {
	a := newAccount(t)
	for name, tc := range map[string]struct {
		change func(*orca.Options)
		want   error
	}{
		"not a Mac":             {func(o *orca.Options) { o.OS = "linux" }, platform.ErrUnsupported},
		"unknown processor":     {func(o *orca.Options) { o.Arch = "riscv64" }, platform.ErrUnsupported},
		"relative home":         {func(o *orca.Options) { o.Home = "home" }, orca.ErrConfig},
		"no topology":           {func(o *orca.Options) { o.Topology = "" }, orca.ErrConfig},
		"version without sum":   {func(o *orca.Options) { o.SHA256 = "" }, orca.ErrConfig},
		"sum without version":   {func(o *orca.Options) { o.Version = "" }, orca.ErrConfig},
		"the newest, whichever": {func(o *orca.Options) { o.Version = "latest" }, orca.ErrConfig},
		"path in the version":   {func(o *orca.Options) { o.Version = "1.2.3/../4" }, orca.ErrConfig},
		"short sum":             {func(o *orca.Options) { o.SHA256 = "abc" }, orca.ErrConfig},
	} {
		o := a.options()
		tc.change(&o)
		if _, err := orca.New(o); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
}

func TestDownloadAddressNamesTheMacsFile(t *testing.T) {
	a := newAccount(t)
	const base = "https://github.com/stablyai/orca/releases/download/v1.2.3/"
	for arch, want := range map[string]string{
		"arm64": base + "Orca-1.2.3-arm64-mac.zip",
		"amd64": base + "Orca-1.2.3-mac.zip",
	} {
		if got := a.unit(func(o *orca.Options) { o.Arch = arch }).DownloadAddress(); got != want {
			t.Errorf("%s: %s, want %s", arch, got, want)
		}
	}
	if got := a.unit(func(o *orca.Options) { o.Version, o.SHA256 = "", "" }).DownloadAddress(); got != "" {
		t.Errorf("without a version: %q", got)
	}
}

func TestPlan(t *testing.T) {
	const (
		none, create = contract.ActionNone, contract.ActionCreate
		entry        = "wskit.orca.plist"
		record       = "installed.json"
		app          = "Orca.app"
	)
	off, on := false, true
	for name, tc := range map[string]struct {
		change  func(*orca.Options)
		setup   func(*testing.T, *account)
		want    map[string]contract.ChangeAction
		blocked bool
	}{
		"nothing there": {want: map[string]contract.ChangeAction{app: create, record: create, entry: create}},
		"own Mac does not start it": {
			change: func(o *orca.Options) { o.Topology = contract.TopologySingle },
			want:   map[string]contract.ChangeAction{app: create, record: create, entry: none},
		},
		"own Mac, start asked for": {
			change: func(o *orca.Options) { o.Topology, o.StartAtLogin = contract.TopologySingle, &on },
			want:   map[string]contract.ChangeAction{app: create, record: create, entry: create},
		},
		"agent account, start turned off": {
			change: func(o *orca.Options) { o.StartAtLogin = &off },
			want:   map[string]contract.ChangeAction{app: create, record: create, entry: none},
		},
		"no version named, none installed": {
			change:  func(o *orca.Options) { o.Version, o.SHA256 = "", "" },
			want:    map[string]contract.ChangeAction{app: none, record: none, entry: none},
			blocked: true,
		},
		"no version named, one installed": {
			change: func(o *orca.Options) { o.Version, o.SHA256 = "", "" },
			setup: func(t *testing.T, a *account) {
				must(t, orcatest.MakeApp(filepath.Join(a.home, "Applications"), "9.9.9"))
			},
			want: map[string]contract.ChangeAction{app: none, record: none, entry: create},
		},
		"another version stays": {
			setup: func(t *testing.T, a *account) {
				must(t, orcatest.MakeApp(filepath.Join(filepath.Dir(a.home), "shared"), "9.9.9"))
			},
			want: map[string]contract.ChangeAction{app: none, record: none, entry: create},
		},
		"another entry starts it already": {
			setup: func(_ *testing.T, a *account) {
				a.write("Library/LaunchAgents/wskit.agent-placement.orca.plist", "<string>/Applications/Orca.app/Contents/MacOS/Orca</string>", 0o600)
			},
			want: map[string]contract.ChangeAction{app: create, record: create, entry: none},
		},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAccount(t)
			if tc.setup != nil {
				tc.setup(t, a)
			}
			p := a.plan(a.unit(tc.change))
			got := actions(p)
			for target, want := range tc.want {
				if got[target] != want {
					t.Errorf("%s: %s, want %s", target, got[target], want)
				}
			}
			if (len(p.BlockedBy) > 0) != tc.blocked {
				t.Errorf("blocked by %q, want blocked %t", p.BlockedBy, tc.blocked)
			}
			if len(a.tools.Downloads) != 0 {
				t.Errorf("plan downloaded %q", a.tools.Downloads)
			}
			absent(t, a.state)
		})
	}
}

func TestPlanNamesTheStartedApp(t *testing.T) {
	a := newAccount(t)
	shared := filepath.Join(filepath.Dir(a.home), "shared")
	must(t, orcatest.MakeApp(shared, version))
	want, err := darwin.RenderAppStartEntry("Written by wskit orca; revert removes it. Do not edit.", "wskit.orca",
		filepath.Join(shared, "Orca.app"), orca.BundleID)
	must(t, err)
	a.write("Library/LaunchAgents/wskit.orca.plist", string(want), 0o600)
	if got := actions(a.plan(a.unit(nil)))["wskit.orca.plist"]; got != contract.ActionNone {
		t.Fatalf("the entry for the shared app: %s, want no change", got)
	}
}

func TestPlanRefusesAForeignStartEntry(t *testing.T) {
	a := newAccount(t)
	path := a.write("Library/LaunchAgents/wskit.orca.plist", "a person's own file\n", 0o600)
	if _, err := a.unit(nil).Plan(t.Context(), contract.Inputs{}); !errors.Is(err, orca.ErrConfig) || !strings.Contains(err.Error(), path) {
		t.Fatalf("plan over a foreign file: %v", err)
	}
}

func TestPrepare(t *testing.T) {
	a := newAccount(t)
	u := a.unit(nil)
	p := a.plan(u)
	if !u.NeedsDownload(t.Context(), p) {
		t.Fatal("a new account needs the download")
	}
	must(t, u.Prepare(t.Context(), p))
	if u.NeedsDownload(t.Context(), p) {
		t.Fatal("a checked app is ready, but a download is announced")
	}
	must(t, u.Prepare(t.Context(), p))
	if len(a.tools.Downloads) != 1 {
		t.Fatalf("downloads %q, want one", a.tools.Downloads)
	}
	absent(t, filepath.Join(a.home, "Applications"))
	must(t, u.Clean())
	absent(t, filepath.Join(a.state, "orca"))
}

func TestPrepareRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		setup func(*account, *orca.Options)
		want  error
	}{
		"another file":      {func(_ *account, o *orca.Options) { o.SHA256 = strings.Repeat("0", 64) }, orca.ErrDownload},
		"another signature": {func(a *account, _ *orca.Options) { a.tools.CheckErr = darwin.ErrAppIdentity }, darwin.ErrAppIdentity},
		"another version": {func(a *account, o *orca.Options) {
			a.tools.Archive = "1.2.4"
			o.SHA256 = a.tools.SHA256()
		}, orca.ErrDownload},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAccount(t)
			u := a.unit(func(o *orca.Options) { tc.setup(a, o) })
			p := a.plan(u)
			if err := u.Prepare(t.Context(), p); !errors.Is(err, tc.want) {
				t.Fatalf("prepare: %v, want %v", err, tc.want)
			}
			absent(t, filepath.Join(a.home, "Applications"))
			if err := u.Apply(t.Context(), nil, p); !errors.Is(err, orca.ErrNotPrepared) || !errors.Is(err, contract.ErrApplyPreflight) {
				t.Fatalf("apply after a refused download: %v", err)
			}
		})
	}
}

// A run that stopped during the download or the unpacking is repeated from
// what is left, and a partial file is never used.
func TestPrepareAfterAnInterruption(t *testing.T) {
	a := newAccount(t)
	u := a.unit(nil)
	p := a.plan(u)
	a.tools.DownloadErr = errMadeUp
	if err := u.Prepare(t.Context(), p); !errors.Is(err, errMadeUp) {
		t.Fatalf("interrupted download: %v", err)
	}
	a.tools.DownloadErr = nil
	a.tools.CheckErr = errMadeUp
	if err := u.Prepare(t.Context(), p); !errors.Is(err, errMadeUp) {
		t.Fatalf("interrupted check: %v", err)
	}
	a.tools.CheckErr = nil
	must(t, u.Prepare(t.Context(), p))
	if len(a.tools.Downloads) != 2 {
		t.Fatalf("downloads %q, want the partial one and one full one", a.tools.Downloads)
	}
}

// process builds a process of the test account.
func process(pid, ppid, nice, pri int, tty, path string, age time.Duration) darwin.SessionProcess {
	return darwin.SessionProcess{PID: pid, PPID: ppid, UID: uid, Nice: nice, Priority: pri, TTY: tty, Path: path, Age: age}
}

func TestCheck(t *testing.T) {
	const old, fresh = time.Hour, time.Minute
	for name, tc := range map[string]struct {
		procs     func(app string) []darwin.SessionProcess
		procErr   error
		noWrapper bool
		want      map[contract.CheckName]orca.CheckState
		outcome   contract.Outcome
	}{
		"new terminals placed": {
			procs: func(app string) []darwin.SessionProcess {
				login := process(20, 10, 0, 31, "ttys001", "/usr/bin/login", fresh)
				login.UID = 0
				return []darwin.SessionProcess{
					process(10, 1, 0, 46, "", app+"/Contents/MacOS/Orca", old),
					process(11, 10, 0, 46, "", app+"/Contents/Frameworks/Orca Helper.app/Contents/MacOS/Orca Helper", old),
					login,
					process(21, 20, 5, 20, "ttys001", "-/bin/zsh", fresh),
					process(30, 11, 0, 31, "ttys002", "/bin/zsh", old),
					process(40, 1, 0, 31, "ttys003", "/bin/zsh", time.Second),
				}
			},
			want:    map[contract.CheckName]orca.CheckState{orca.CheckPriority: orca.StatePass, orca.CheckTerminal: orca.StatePass},
			outcome: contract.OutcomeVerified,
		},
		"newest terminal outside": {
			procs: func(app string) []darwin.SessionProcess {
				return []darwin.SessionProcess{
					process(10, 1, 0, 46, "", app+"/Contents/MacOS/Orca", old),
					process(30, 10, 5, 20, "ttys002", "/bin/zsh", old),
					process(31, 10, 0, 31, "ttys003", "/bin/zsh", fresh),
				}
			},
			want:    map[contract.CheckName]orca.CheckState{orca.CheckPriority: orca.StatePass, orca.CheckTerminal: orca.StateFail},
			outcome: contract.OutcomeDeferred,
		},
		"nice alone is not enough": {
			procs: func(app string) []darwin.SessionProcess {
				return []darwin.SessionProcess{
					process(10, 1, 0, 46, "", app+"/Contents/MacOS/Orca", old),
					process(31, 10, 5, 26, "ttys003", "/bin/zsh", fresh),
				}
			},
			want:    map[contract.CheckName]orca.CheckState{orca.CheckTerminal: orca.StateFail},
			outcome: contract.OutcomeDeferred,
		},
		"Orca itself lowered, no terminal": {
			procs: func(app string) []darwin.SessionProcess {
				return []darwin.SessionProcess{process(10, 1, 5, 20, "", app+"/Contents/MacOS/Orca", old)}
			},
			want:    map[contract.CheckName]orca.CheckState{orca.CheckPriority: orca.StateFail, orca.CheckTerminal: orca.StateUnknown},
			outcome: contract.OutcomeDeferred,
		},
		"Orca of another account": {
			procs: func(app string) []darwin.SessionProcess {
				p := process(10, 1, 0, 46, "", app+"/Contents/MacOS/Orca", old)
				p.UID = uid + 1
				return []darwin.SessionProcess{p}
			},
			want:    map[contract.CheckName]orca.CheckState{orca.CheckPriority: orca.StateUnknown, orca.CheckTerminal: orca.StateUnknown},
			outcome: contract.OutcomeDeferred,
		},
		"processes hidden": {
			procErr: errMadeUp,
			want:    map[contract.CheckName]orca.CheckState{orca.CheckPriority: orca.StateUnknown, orca.CheckTerminal: orca.StateUnknown},
			outcome: contract.OutcomeDeferred,
		},
		"no wrapper": {
			noWrapper: true,
			want:      map[contract.CheckName]orca.CheckState{orca.CheckWrapper: orca.StateFail},
			outcome:   contract.OutcomeStale,
		},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAccount(t)
			folder := filepath.Join(a.home, "Applications")
			must(t, orcatest.MakeApp(folder, version))
			if tc.procs != nil {
				a.tools.Processes = tc.procs(filepath.Join(folder, "Orca.app"))
			}
			a.tools.ProcessErr = tc.procErr
			if !tc.noWrapper {
				a.write(".local/bin/agent-work-shell", string(darwin.RenderShellWrapper(darwin.DefaultWrapperPaths())), 0o755)
			}
			off := false
			r, err := a.unit(func(o *orca.Options) { o.StartAtLogin = &off }).Check(t.Context())
			must(t, err)
			for check, want := range tc.want {
				if got := r.State(check); got != want {
					t.Errorf("%s: %s, want %s (%+v)", check, got, want, r.Checks)
				}
			}
			if got := r.Outcome(); got != tc.outcome {
				t.Errorf("outcome %s, want %s (%+v)", got, tc.outcome, r.Checks)
			}
		})
	}
}

func TestCheckFindsWhatIsWrongOnDisk(t *testing.T) {
	a := newAccount(t)
	r, err := a.unit(nil).Check(t.Context())
	must(t, err)
	for _, name := range []contract.CheckName{orca.CheckApp, orca.CheckVersion, orca.CheckStart, orca.CheckWrapper} {
		if r.State(name) != orca.StateFail {
			t.Errorf("empty account, %s: %s, want fail", name, r.State(name))
		}
	}

	must(t, orcatest.MakeApp(filepath.Join(a.home, "Applications"), "9.9.9"))
	other := a.write("Library/LaunchAgents/other.plist", "/Applications/Orca.app/Contents/MacOS/Orca serve", 0o600)
	a.tools.CheckErr = darwin.ErrAppIdentity
	r, err = a.unit(nil).Check(t.Context())
	must(t, err)
	for _, name := range []contract.CheckName{orca.CheckApp, orca.CheckVersion, orca.CheckStart} {
		if r.State(name) != orca.StateFail {
			t.Errorf("wrong app, %s: %s, want fail", name, r.State(name))
		}
	}
	if !strings.Contains(r.Checks[2].Detail, other) {
		t.Errorf("the start check does not name %s: %s", other, r.Checks[2].Detail)
	}
	if r.Outcome() != contract.OutcomeStale {
		t.Errorf("outcome %s", r.Outcome())
	}
}

func TestSteps(t *testing.T) {
	a := newAccount(t)
	host := a.unit(func(o *orca.Options) { o.Arguments = " --config 'setup.toml'" })
	r, err := host.Check(t.Context())
	must(t, err)
	text := host.StepsText("the target workstation", "agent", host.Steps(r))
	for _, want := range []string{
		"HAND-OVER\n", "  1. ", "It worked when: ",
		`Under "Default shell" choose "Custom shell" and enter: ` + filepath.Join(a.home, ".local/bin/agent-work-shell"),
		`click "Create link"`, `"Access link" works like a password`, "Sign out of this account",
		"wskit orca verify --config 'setup.toml' shows \"PASS orca-terminal\"",
		"  Verify:   wskit orca verify --config 'setup.toml'\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("host steps miss %q:\n%s", want, text)
		}
	}

	own := a.unit(func(o *orca.Options) { o.Topology = contract.TopologySingle })
	r, err = own.Check(t.Context())
	must(t, err)
	text = own.StepsText("the target workstation", "person", own.Steps(r))
	if strings.Contains(text, "Create link") || strings.Contains(text, "Sign out") || !strings.Contains(text, `"Add server"`) {
		t.Errorf("own Mac steps:\n%s", text)
	}
}

func TestCheckRemoval(t *testing.T) {
	a := newAccount(t)
	u := a.unit(nil)
	app := filepath.Join(a.home, "Applications", "Orca.app")
	must(t, u.CheckRemoval(t.Context(), app))
	a.tools.Processes = []darwin.SessionProcess{process(11, 1, 0, 46, "", app+"/Contents/MacOS/Orca", time.Hour)}
	if err := u.CheckRemoval(t.Context(), app); !errors.Is(err, orca.ErrRunning) {
		t.Fatalf("while Orca runs: %v", err)
	}
	a.tools.Processes, a.tools.CheckErr = nil, darwin.ErrAppIdentity
	if err := u.CheckRemoval(t.Context(), app); !errors.Is(err, orca.ErrDrift) {
		t.Fatalf("another app in its place: %v", err)
	}
}

// lateFolder stands in for a run of the engine in which somebody makes a folder
// at the app's place, after the last look at it.
type lateFolder struct {
	contract.Tx
	contract.FileTx
	folder string
}

func (l lateFolder) ReplaceFile(context.Context, string, contract.Digest, []byte) error {
	return os.MkdirAll(l.folder, 0o700)
}

// An app folder that appears during the command is not replaced, also when it
// is still empty.
func TestApplyNeverReplacesWhatAppeared(t *testing.T) {
	a := newAccount(t)
	u := a.unit(nil)
	p := a.plan(u)
	must(t, u.Prepare(t.Context(), p))
	app := filepath.Join(a.home, "Applications", "Orca.app")
	if err := u.Apply(t.Context(), lateFolder{folder: app}, p); !errors.Is(err, orca.ErrDrift) || !strings.Contains(err.Error(), app) {
		t.Fatalf("apply over a folder that appeared: %v", err)
	}
	if left, err := os.ReadDir(app); err != nil || len(left) != 0 {
		t.Fatalf("the folder was replaced: %v (err %v)", left, err)
	}
}

func TestContextStopsTheUnit(t *testing.T) {
	a := newAccount(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := a.unit(nil).Plan(ctx, contract.Inputs{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("plan after a cancel: %v", err)
	}
}

func TestApplyRechecksStagedBundleSignatureAndVersion(t *testing.T) {
	t.Run("tampered signature keeps inode", func(t *testing.T) {
		a := newAccount(t)
		u := a.unit(nil)
		p := a.plan(u)
		must(t, u.Prepare(t.Context(), p))
		// Edit inside staged bundle without changing Orca.app's directory inode.
		a.tools.CheckErr = darwin.ErrAppIdentity
		if err := u.Apply(t.Context(), lateFolder{folder: filepath.Join(a.state, "unused")}, p); !errors.Is(err, orca.ErrNotPrepared) {
			t.Fatalf("Apply after signature tamper = %v, want ErrNotPrepared", err)
		}
		absent(t, filepath.Join(a.home, "Applications", "Orca.app"))
	})

	t.Run("tampered version keeps inode", func(t *testing.T) {
		a := newAccount(t)
		u := a.unit(nil)
		p := a.plan(u)
		must(t, u.Prepare(t.Context(), p))
		stagedVersion := filepath.Join(a.state, "orca", "download", "unpacked", "Orca.app", "version")
		must(t, os.WriteFile(stagedVersion, []byte("9.9.9"), 0o600))
		if err := u.Apply(t.Context(), lateFolder{folder: filepath.Join(a.state, "unused")}, p); !errors.Is(err, orca.ErrNotPrepared) {
			t.Fatalf("Apply after version tamper = %v, want ErrNotPrepared", err)
		}
		absent(t, filepath.Join(a.home, "Applications", "Orca.app"))
	})
}
