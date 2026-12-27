package runawaywatch

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/contract/contracttest"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin/darwintest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

const testUID = 501

// testNow is the fixed time of the made-up Mac.
var testNow = time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func gib(v float64) *float64 { return &v }

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // a file in the test's own folder
	must(t, err)
	return string(data)
}

// mac is a made-up Mac: one home folder, one Python and one launchctl. The
// real engine makes the changes.
type mac struct {
	root, home, python, copies string
	ctl                        *platformtest.UserLaunchctl
	table                      *platformtest.ProcessTable
}

// watchStep is an install or a removal.
type watchStep interface {
	contract.Unit
	Provider() contract.StateProvider
}

func newMac(t *testing.T) *mac {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	must(t, os.Chmod(root, 0o700)) //nolint:gosec // private test folder for the engine journal
	m := &mac{
		root: root, home: filepath.Join(root, "home"), copies: filepath.Join(root, "copies"),
		python: filepath.Join(root, "python3"),
		ctl:    platformtest.NewUserLaunchctl(testUID, Label),
		table:  platformtest.NewProcessTable("boot"),
	}
	must(t, os.Mkdir(m.home, 0o700))
	must(t, os.Mkdir(m.copies, 0o700))
	must(t, os.WriteFile(m.python, []byte("#!/bin/sh\n"), 0o700)) //nolint:gosec // a made-up program
	m.setMemory(64)
	m.ctl.OnStart(func(arguments []string, pid int) { m.report(t, arguments, pid, nil) })
	return m
}

// engine returns the engine of one command run.
func (m *mac) engine(t *testing.T, step watchStep) *engine.Engine {
	t.Helper()
	cont := platformtest.NewContainment(m.table)
	cont.SetRun(func(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		darwintest.CheckJobFile(t, spec)
		res, err := m.ctl.Run(ctx, platform.ExecSpec{Argv: spec.Argv, Env: spec.Env, Dir: spec.Dir})
		if spec.Output != nil {
			_, _ = spec.Output.Write([]byte(res.Stdout))
		}
		if spec.Stderr != nil {
			_, _ = spec.Stderr.Write([]byte(res.Stderr))
		}
		return contract.CommandResult{ExitCode: res.ExitCode}, err
	})
	eng, err := engine.New(engine.Options{
		JournalDir: filepath.Join(m.root, "journal"), HostLock: filepath.Join(m.root, "host.lock"),
		Scope: contract.ScopeUser, Containment: cont, Inspector: m.table.Inspector(m.table.Spawn()),
		Providers: map[contract.StateProviderName]contract.StateProvider{contract.ProviderLaunchd: step.Provider()},
		Sink:      contracttest.NewFakeSink(64),
	})
	must(t, err)
	return eng
}

func (m *mac) setMemory(installedGiB int) {
	m.ctl.Other(func(argv []string) (platform.ExecResult, bool) {
		if !slices.Equal(argv, []string{sysctlBin, "-n", "hw.memsize"}) {
			return platform.ExecResult{}, false
		}
		return platform.ExecResult{Stdout: strconv.Itoa(installedGiB*bytesPerGiB) + "\n"}, true
	})
}

// report writes the status file that the started watch would write.
func (m *mac) report(t *testing.T, arguments []string, pid int, change func(map[string]any)) {
	t.Helper()
	i := slices.Index(arguments, "--status-file")
	if i < 0 {
		t.Errorf("the watch was started without a status file: %q", arguments)
		return
	}
	status := map[string]any{
		"schema": statusSchema, "pid": pid, "checked_at": testNow.Format(time.RFC3339), "mode": modeEnforce,
		"programs_seen": 120, "programs_watched": 7, "disk_free_gib": 81.5, "disk_floor_gib": 25,
	}
	if change != nil {
		change(status)
	}
	data, err := json.Marshal(status)
	must(t, err)
	must(t, os.MkdirAll(filepath.Dir(arguments[i+1]), 0o700))
	must(t, os.WriteFile(arguments[i+1], data, 0o600))
}

func (m *mac) unit(t *testing.T, l Limits) *Unit {
	t.Helper()
	uid := testUID
	u, err := New(t.Context(), Options{
		Home: m.home, CopyDir: m.copies, HeavyJobsDir: filepath.Join(m.root, "heavy-jobs"), Limits: l, OS: platform.Darwin, UID: &uid, Runner: m.ctl,
		Pythons: []string{filepath.Join(m.home, "absent"), m.python},
		Now:     func() time.Time { return testNow }, ReadyWait: 50 * time.Millisecond, Poll: time.Millisecond,
	})
	must(t, err)
	return u
}

func (m *mac) run(t *testing.T, step watchStep) (contract.Plan, error) {
	t.Helper()
	eng := m.engine(t, step)
	p, err := eng.Plan(t.Context(), step, contract.Inputs{})
	must(t, err)
	must(t, eng.RecordAccountBaseline(t.Context(), step))
	return p, eng.Apply(t.Context(), step, p)
}

func (m *mac) install(t *testing.T) *Unit {
	t.Helper()
	u := m.unit(t, Limits{})
	_, err := m.run(t, u)
	must(t, err)
	return u
}

// files returns every file below the home folder with its content.
func (m *mac) files(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	must(t, filepath.WalkDir(m.home, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			out[path] = read(t, path)
		}
		return err
	}))
	return out
}

func actions(p contract.Plan) []contract.ChangeAction {
	var out []contract.ChangeAction
	for _, ch := range p.Changes {
		out = append(out, ch.Action)
	}
	return out
}

func TestInstall(t *testing.T) {
	t.Parallel()
	m := newMac(t)
	u := m.unit(t, Limits{})

	p, err := u.Plan(t.Context(), contract.Inputs{})
	must(t, err)
	if got, want := actions(p), []contract.ChangeAction{contract.ActionCreate, contract.ActionCreate, contract.ActionSet}; !slices.Equal(got, want) {
		t.Fatalf("planned %v, want %v", got, want)
	}
	if len(m.files(t)) != 0 || len(m.ctl.Changes()) != 0 {
		t.Fatal("the preview changed something")
	}

	_, err = m.run(t, u)
	must(t, err)
	arguments, _, path := m.ctl.Running()
	want := []string{
		m.python, "-I", u.scriptPath(), "--platform", "darwin", "--role", "worker", "--uid", "501", "--enforce",
		"--interval", "3", "--rss-cap-gib", "6", "--free-memory-floor-gib", "4", "--disk-free-floor-gib", "25",
		"--disk-floor-action", "warn", "--heavy-jobs-dir", filepath.Join(m.root, "heavy-jobs"), "--log-file", u.LogPath(), "--status-file", u.statusPath(),
	}
	if !slices.Equal(arguments, want) || path != u.plistPath() {
		t.Fatalf("running %q from %s\nwant %q from %s", arguments, path, want, u.plistPath())
	}
	if read(t, u.scriptPath()) != string(u.script) {
		t.Fatal("the installed program is not the embedded one")
	}
	for path := range m.files(t) {
		if !strings.HasPrefix(path, m.home+"/") {
			t.Errorf("%s is outside the account", path)
		}
	}
	rep, err := u.Check(t.Context())
	must(t, err)
	if !rep.Healthy() || !rep.Installed || !rep.RunsNow || !rep.RunsAfterSignIn {
		t.Fatalf("report after the install: %+v", rep)
	}
}

func TestSecondInstallChangesNothing(t *testing.T) {
	t.Parallel()
	m := newMac(t)
	u := m.install(t)
	files, changes := m.files(t), len(m.ctl.Changes())

	p, err := m.run(t, u)
	must(t, err)
	if slices.ContainsFunc(actions(p), func(a contract.ChangeAction) bool { return a != contract.ActionNone }) {
		t.Fatalf("the second run plans %v", actions(p))
	}
	if after := m.files(t); len(after) != len(files) {
		t.Fatalf("the second run left %d files, want %d", len(after), len(files))
	}
	for path, content := range m.files(t) {
		if files[path] != content {
			t.Errorf("the second run changed %s", path)
		}
	}
	if len(m.ctl.Changes()) != changes {
		t.Fatalf("the second run touched launchd: %q", m.ctl.Changes()[changes:])
	}
}

func TestNewLimitsRestartTheWatch(t *testing.T) {
	t.Parallel()
	m := newMac(t)
	m.install(t)
	_, before, _ := m.ctl.Running()

	u := m.unit(t, Limits{Role: RoleDesktop, FreeDiskFloor: gib(40)})
	p, err := m.run(t, u)
	must(t, err)
	if want := []contract.ConfigKey{ConfigRole, ConfigFreeDiskFloor}; !slices.Equal(p.NonDefaults, want) {
		t.Errorf("own values %v, want %v", p.NonDefaults, want)
	}
	arguments, pid, _ := m.ctl.Running()
	if pid == before {
		t.Fatal("the watch still runs with the old limits")
	}
	text := strings.Join(arguments, " ")
	for _, want := range []string{"--role desktop", "--rss-cap-gib 4 ", "--disk-free-floor-gib 40 "} {
		if !strings.Contains(text, want) {
			t.Errorf("arguments %q lack %q", text, want)
		}
	}
}

func TestStoppedWatchIsStartedAgain(t *testing.T) {
	t.Parallel()
	m := newMac(t)
	u := m.install(t)
	m.ctl.Unload()
	p, err := m.run(t, u)
	must(t, err)
	if got, want := actions(p), []contract.ChangeAction{contract.ActionNone, contract.ActionNone, contract.ActionSet}; !slices.Equal(got, want) {
		t.Fatalf("planned %v, want %v", got, want)
	}
	if arguments, _, _ := m.ctl.Running(); arguments == nil {
		t.Fatal("the watch does not run")
	}
}

func TestOldProgramGoesAfterAnUpdate(t *testing.T) {
	t.Parallel()
	m := newMac(t)
	old := m.unit(t, Limits{})
	old.script = append(slices.Clone(old.script), "# an earlier version\n"...)
	_, err := m.run(t, old)
	must(t, err)

	u := m.unit(t, Limits{})
	_, err = m.run(t, u)
	must(t, err)
	if _, err := os.Stat(old.scriptPath()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the old program is still there: %v", err)
	}
	if arguments, _, _ := m.ctl.Running(); !slices.Contains(arguments, u.scriptPath()) {
		t.Fatalf("running %q, want the new program", arguments)
	}
}

// Beside the program only the kit's own unchanged versions are removed.
func TestOtherFilesBesideTheProgramStay(t *testing.T) {
	t.Parallel()
	m := newMac(t)
	u := m.unit(t, Limits{})
	must(t, os.MkdirAll(u.programDir(), 0o700))
	var own []string
	for _, name := range []string{"agent-runaway-watchdog-mine.py", "agent-runaway-watchdog-0123456789ab.py"} {
		path := filepath.Join(u.programDir(), name)
		must(t, os.WriteFile(path, []byte("# "+name+"\n"), 0o600))
		own = append(own, path)
	}
	for _, step := range []watchStep{u, Removal{u}} {
		_, err := m.run(t, step)
		must(t, err)
		for _, path := range own {
			if read(t, path) != "# "+filepath.Base(path)+"\n" {
				t.Errorf("%T changed %s", step, path)
			}
		}
	}
}

func TestFailedStartPutsEverythingBack(t *testing.T) {
	t.Parallel()
	t.Run("first install", func(t *testing.T) {
		t.Parallel()
		m := newMac(t)
		u := m.unit(t, Limits{})
		m.ctl.FailBootstraps(1)
		if _, err := m.run(t, u); !errors.Is(err, darwin.ErrUserAgent) {
			t.Fatalf("install with a failing launchctl: %v", err)
		}
		if files := m.files(t); len(files) != 0 {
			t.Fatalf("files left behind: %v", files)
		}
		if arguments, _, _ := m.ctl.Running(); arguments != nil {
			t.Fatalf("still running %q", arguments)
		}
		// The same command works once launchctl does.
		if _, err := m.run(t, u); err != nil {
			t.Fatalf("install again: %v", err)
		}
	})
	t.Run("changed limits", func(t *testing.T) {
		t.Parallel()
		m := newMac(t)
		first := m.install(t)
		before, _, _ := m.ctl.Running()
		start := read(t, first.plistPath())

		u := m.unit(t, Limits{ProgramMemory: gib(9)})
		m.ctl.FailBootstraps(1)
		if _, err := m.run(t, u); !errors.Is(err, darwin.ErrUserAgent) {
			t.Fatalf("change with a failing launchctl: %v", err)
		}
		if read(t, first.plistPath()) != start {
			t.Error("the start file was not put back")
		}
		if arguments, _, _ := m.ctl.Running(); !slices.Equal(arguments, before) {
			t.Fatalf("running %q, want the earlier limits %q", arguments, before)
		}
	})
}

func TestWatchThatNeverReportsIsNotInstalled(t *testing.T) {
	t.Parallel()
	m := newMac(t)
	m.ctl.OnStart(nil)
	u := m.unit(t, Limits{})
	if _, err := m.run(t, u); err == nil {
		t.Fatal("an install without a sign of life succeeded")
	}
	if files := m.files(t); len(files) != 0 {
		t.Fatalf("files left behind: %v", files)
	}
}

func TestPersonHasToActFirst(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		prepare func(*testing.T, *mac)
		want    string
	}{
		"nobody signed in": {func(_ *testing.T, m *mac) { m.ctl.SetSignedOut(true) }, "Sign in with it at the Mac's screen"},
		"switched off":     {func(_ *testing.T, m *mac) { m.ctl.SetDisabled(true) }, "launchctl enable gui/501/" + Label},
		"no Python":        {func(t *testing.T, m *mac) { must(t, os.Remove(m.python)) }, "xcode-select --install"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newMac(t)
			tc.prepare(t, m)
			u := m.unit(t, Limits{})
			p, err := u.Plan(t.Context(), contract.Inputs{})
			must(t, err)
			if len(p.BlockedBy) != 1 || !strings.Contains(p.BlockedBy[0], tc.want) {
				t.Fatalf("blocked by %q, want one line with %q", p.BlockedBy, tc.want)
			}
			eng := m.engine(t, u)
			must(t, eng.RecordAccountBaseline(t.Context(), u))
			if err := eng.Apply(t.Context(), u, p); !errors.Is(err, ErrBlocked) {
				t.Fatalf("apply: %v, want ErrBlocked", err)
			}
			if len(m.files(t)) != 0 || len(m.ctl.Changes()) != 0 {
				t.Fatal("a blocked install changed something")
			}
		})
	}
}

func TestForeignStartFileStays(t *testing.T) {
	t.Parallel()
	m := newMac(t)
	u := m.unit(t, Limits{})
	must(t, os.MkdirAll(filepath.Dir(u.plistPath()), 0o700))
	for name, content := range map[string]string{
		"not a start file": "somebody's notes",
		"another program": `<plist version="1.0"><dict><key>Label</key><string>` + Label +
			`</string><key>ProgramArguments</key><array><string>/made/up/other</string></array></dict></plist>`,
	} {
		must(t, os.WriteFile(u.plistPath(), []byte(content), 0o600))
		for _, step := range []contract.Unit{u, Removal{u}} {
			if _, err := step.Plan(t.Context(), contract.Inputs{}); !errors.Is(err, ErrForeign) {
				t.Errorf("%s: plan %T: %v, want ErrForeign", name, step, err)
			}
		}
	}
	if len(m.ctl.Changes()) != 0 {
		t.Fatal("launchd was changed")
	}
}

func TestChangeAfterThePreviewIsRefused(t *testing.T) {
	t.Parallel()
	m := newMac(t)
	u := m.unit(t, Limits{})
	eng := m.engine(t, u)
	p, err := eng.Plan(t.Context(), u, contract.Inputs{})
	must(t, err)
	must(t, eng.RecordAccountBaseline(t.Context(), u))
	must(t, os.MkdirAll(u.programDir(), 0o700))
	must(t, os.WriteFile(u.scriptPath(), []byte("# not the previewed state\n"), 0o600))
	if err := eng.Apply(t.Context(), u, p); !errors.Is(err, ErrEdited) {
		t.Fatalf("apply: %v, want ErrEdited", err)
	}
	if arguments, _, _ := m.ctl.Running(); arguments != nil {
		t.Fatal("the watch was started")
	}
}

func TestRemovalKeepsTheLog(t *testing.T) {
	t.Parallel()
	m := newMac(t)
	u := m.install(t)
	must(t, os.WriteFile(u.LogPath(), []byte("{}\n"), 0o600))

	_, err := m.run(t, Removal{u})
	must(t, err)
	if arguments, _, _ := m.ctl.Running(); arguments != nil {
		t.Fatalf("still running %q", arguments)
	}
	left := m.files(t)
	delete(left, u.LogPath())
	delete(left, u.statusPath())
	if len(left) != 0 {
		t.Fatalf("files left behind: %v", left)
	}
	if _, err := os.Stat(u.LogPath()); err != nil {
		t.Fatalf("the log is gone: %v", err)
	}

	p, err := Removal{u}.Plan(t.Context(), contract.Inputs{})
	must(t, err)
	if slices.ContainsFunc(actions(p), func(a contract.ChangeAction) bool { return a != contract.ActionNone }) {
		t.Fatalf("a second removal plans %v", actions(p))
	}
}

func TestReceiptRevertRemovesTheWatch(t *testing.T) {
	t.Parallel()
	m := newMac(t)
	u := m.install(t)
	tx := &recordingTx{}
	must(t, u.Revert(t.Context(), tx, contract.Receipt{Unit: u.ID()}))
	want := []string{string(darwin.UserAgentKey(Label)) + "=" + darwin.UserAgentAbsent().Value, u.plistPath(), u.scriptPath()}
	if !slices.Equal(tx.steps, want) {
		t.Fatalf("revert did %q, want %q", tx.steps, want)
	}
	if err := u.Revert(t.Context(), tx, contract.Receipt{Unit: contract.UnitShell}); !errors.Is(err, contract.ErrApplyPreflight) {
		t.Fatalf("receipt of another unit: %v", err)
	}
}

// recordingTx notes the order of the changes and makes none. The embedded
// nil interface makes every other call a test failure.
type recordingTx struct {
	contract.Tx
	steps []string
}

func (r *recordingTx) SetState(_ context.Context, _ contract.StateProvider, key contract.StateKey, want contract.State) error {
	r.steps = append(r.steps, string(key)+"="+want.Value)
	return nil
}

func (r *recordingTx) ReplaceFile(_ context.Context, path string, _ contract.Digest, data []byte) error {
	if data == nil {
		r.steps = append(r.steps, path)
	}
	return nil
}

func (r *recordingTx) ReadBackup(context.Context, contract.RunID, string) ([]byte, error) {
	return nil, nil
}

func TestStartFileEscapesThePath(t *testing.T) {
	t.Parallel()
	u := newMac(t).unit(t, Limits{})
	arguments := []string{"/made/up/R&D <x>/python3", `--say="a"`}
	data, err := u.render(arguments)
	must(t, err)
	label, got, err := darwin.ParseUserAgent(data)
	must(t, err)
	if label != Label || !slices.Equal(got, arguments) {
		t.Fatalf("label %q with %q, want %q", label, got, arguments)
	}
	if strings.Contains(string(data), "__") {
		t.Fatalf("a placeholder is left:\n%s", data)
	}
	// launchd cuts an argument at a line break that is written as a number.
	if strings.Contains(string(data), "&#") {
		t.Errorf("a character is written as a number:\n%s", data)
	}
	if _, err := u.render([]string{"/made/up/one\ntwo"}); !errors.Is(err, darwin.ErrPlistText) {
		t.Errorf("an argument with a line break: %v", err)
	}
}

func TestNewRefusesBadRequests(t *testing.T) {
	t.Parallel()
	uid, root := testUID, 0
	base := Options{
		Home: "/made/up/home", OS: platform.Darwin, UID: &uid, HeavyJobsDir: "/made/up/heavy-jobs",
		Runner: platformtest.NewUserLaunchctl(testUID, Label),
	}
	for name, tc := range map[string]struct {
		change func(*Options)
		want   error
	}{
		"Linux":         {func(o *Options) { o.OS = platform.Linux }, platform.ErrUnsupported},
		"root":          {func(o *Options) { o.UID = &root }, ErrConfig},
		"no home":       {func(o *Options) { o.Home = "" }, ErrConfig},
		"relative home": {func(o *Options) { o.Home = "home" }, ErrConfig},
		"unknown role":  {func(o *Options) { o.Limits.Role = "server" }, ErrConfig},
		"negative":      {func(o *Options) { o.Limits.FreeMemoryFloor = gib(-1) }, ErrConfig},
		"no memory cap": {func(o *Options) { o.Limits.ProgramMemory = gib(0) }, ErrConfig},
		"no disk floor": {func(o *Options) { o.Limits.FreeDiskFloor = gib(0) }, ErrConfig},
		"too much":      {func(o *Options) { o.Limits.ProgramMemory = gib(5000) }, ErrConfig},
		"no heavy jobs": {func(o *Options) { o.HeavyJobsDir = "" }, ErrConfig},
	} {
		o := base
		tc.change(&o)
		if _, err := New(t.Context(), o); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
	if _, err := New(t.Context(), base); err != nil {
		t.Errorf("a valid request: %v", err)
	}
}
