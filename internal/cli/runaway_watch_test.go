package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin/darwintest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/runawaywatch"
)

const (
	rwUnit    = "runaway-watch"
	rwTestUID = 501
)

// watchMac is a made-up Mac for the runaway-watch commands: made-up folders,
// a fake launchctl and the real engine.
type watchMac struct {
	t     *testing.T
	root  string
	opts  Options
	ctl   *platformtest.UserLaunchctl
	table *platformtest.ProcessTable
	// free is the free disk space that the started watch reports.
	free float64
}

func newWatchMac(t *testing.T) *watchMac {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o700); err != nil { //nolint:gosec // private test folder for the engine journal
		t.Fatal(err)
	}
	m := &watchMac{
		t: t, root: root, free: 81.5,
		ctl:   platformtest.NewUserLaunchctl(rwTestUID, runawaywatch.Label),
		table: platformtest.NewProcessTable("boot"),
	}
	for _, dir := range []string{m.home(), filepath.Join(m.stateDir(), rwCopyDirName)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	m.write(filepath.Join(root, "python3"), "#!/bin/sh\n", 0o700)
	m.ctl.OnStart(m.report)
	m.ctl.Other(func([]string) (platform.ExecResult, bool) {
		return platform.ExecResult{Stdout: strconv.Itoa(64 << 30)}, true
	})
	uid := rwTestUID
	m.opts = Options{
		accountHome: m.home(),
		Getenv: func(key string) string {
			return map[string]string{"HOME": m.home(), "XDG_STATE_HOME": filepath.Join(root, "state")}[key]
		},
		RunawayWatch: &RunawayWatchHooks{
			OS: platform.Darwin, UID: &uid, Runner: m.ctl, Pythons: []string{filepath.Join(root, "python3")},
			ReadyWait: 50 * time.Millisecond, Poll: time.Millisecond,
		},
	}
	return m
}

func (m *watchMac) home() string     { return filepath.Join(m.root, "home") }
func (m *watchMac) stateDir() string { return filepath.Join(m.root, "state", "agent-workstation-kit") }
func (m *watchMac) log() string {
	return filepath.Join(m.home(), "Library", "Logs", "agent-workstation-kit", "kills.jsonl")
}

func (m *watchMac) write(path, content string, mode os.FileMode) {
	m.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		m.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil { //nolint:gosec // the test's own file
		m.t.Fatal(err)
	}
}

// report writes the status file that the started watch would write.
func (m *watchMac) report(arguments []string, pid int) {
	i := slices.Index(arguments, "--status-file")
	if i < 0 {
		m.t.Errorf("the watch was started without a status file: %q", arguments)
		return
	}
	data, err := json.Marshal(map[string]any{
		"schema": "agent-runaway-watchdog-status/1", "pid": pid, "checked_at": time.Now().UTC().Format(time.RFC3339),
		"mode": "enforce", "programs_seen": 120, "programs_watched": 7, "disk_free_gib": m.free,
	})
	if err != nil {
		m.t.Fatal(err)
	}
	m.write(arguments[i+1], string(data), 0o600)
}

// as is one process of the account.
func (m *watchMac) as(self platform.ProcessIdentity) Options {
	cont := platformtest.NewContainment(m.table)
	cont.SetRun(func(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		darwintest.CheckJobFile(m.t, spec)
		res, err := m.ctl.Run(ctx, platform.ExecSpec{Argv: spec.Argv, Env: spec.Env, Dir: spec.Dir})
		if spec.Output != nil {
			_, _ = spec.Output.Write([]byte(res.Stdout))
		}
		if spec.Stderr != nil {
			_, _ = spec.Stderr.Write([]byte(res.Stderr))
		}
		return contract.CommandResult{ExitCode: res.ExitCode}, err
	})
	opts := m.opts
	opts.userEngine = &userEngineParts{inspector: m.table.Inspector(self), containment: cont}
	return opts
}

// run executes one runaway-watch command and checks its exit code.
func (m *watchMac) run(want contract.ExitCode, args ...string) result {
	m.t.Helper()
	return m.wskit(want, append([]string{rwUnit}, args...)...)
}

// wskit executes one command and checks its exit code.
func (m *watchMac) wskit(want contract.ExitCode, args ...string) result {
	m.t.Helper()
	self := m.table.Spawn()
	defer m.table.Kill(self)
	r := executeWithOpts(m.t, m.as(self), args...)
	if got := ExitCodeFor(r.err); got != want {
		m.t.Fatalf("wskit %q: exit %d, want %d (%v)\n%s%s", args, got, want, r.err, r.stdout, r.stderr)
	}
	return r
}

func (m *watchMac) startFile() string {
	return filepath.Join(m.home(), "Library", "LaunchAgents", runawaywatch.Label+".plist")
}

func (m *watchMac) program() string {
	m.t.Helper()
	arguments, _, _ := m.ctl.Running()
	if len(arguments) < 3 {
		m.t.Fatalf("the watch does not run: %q", arguments)
	}
	return arguments[2]
}

func (m *watchMac) says(r result, want ...string) {
	m.t.Helper()
	for _, w := range want {
		if !strings.Contains(r.stdout, w) {
			m.t.Errorf("the output lacks %q:\n%s", w, r.stdout)
		}
	}
}

func (m *watchMac) installed() bool {
	arguments, _, _ := m.ctl.Running()
	return arguments != nil
}

func TestRunawayWatchLifecycle(t *testing.T) {
	t.Parallel()
	m := newWatchMac(t)

	m.says(m.run(contract.ExitDone, "plan"), "every program of another account", "runaway_watch.free_disk_floor_gib = 25",
		"create "+m.home(), "start the watch now, and again after each sign-in")
	m.says(m.run(contract.ExitDone, "apply"), apPreviewNotice)
	m.says(m.run(contract.ExitDone, "status"), "The watch is not installed. To install it, run: wskit runaway-watch apply --apply")
	m.says(m.run(contract.ExitDriftFound, "verify"), "FAIL The watch is not installed")
	m.says(m.run(contract.ExitDone, "revert", "--apply"), "there is nothing to remove")
	if m.installed() || len(m.ctl.Changes()) != 0 {
		t.Fatal("the watch was installed without apply --apply")
	}

	m.says(m.run(contract.ExitDone, "apply", "--apply"), "The watch is installed.", "PASS The watch runs now.",
		"PASS The watch starts after each sign-in")
	if !m.installed() {
		t.Fatal("the watch does not run after the install")
	}
	changes := len(m.ctl.Changes())
	m.says(m.run(contract.ExitDone, "apply", "--apply"), "Nothing to change.")
	if len(m.ctl.Changes()) != changes {
		t.Fatal("a second install restarted the watch")
	}
	m.says(m.run(contract.ExitDone, "verify"), "PASS The watch runs now.")

	m.write(m.log(), `{"schema":"agent-runaway-watchdog/1","timestamp":"2026-12-20T07:00:00Z","mode":"enforce","comm":"node","pid":41,`+
		`"signals":["SIGTERM"],"reason":"single_pid_rss_cap_exceeded (x)","metrics":{"rss_mib":6656,"cap_gib":6}}`+"\n", 0o600)
	m.says(m.run(contract.ExitDone, "status"), "node (process 41) stopped. It used 6.5 GiB of memory; the limit is 6 GiB.",
		"Free disk space: 81.5 GiB. The floor is 25 GiB.", "Log file: "+m.log())

	m.says(m.run(contract.ExitDone, "revert"), "stop the watch, and do not start it again", apRevertPreview)
	if !m.installed() {
		t.Fatal("the preview removed the watch")
	}
	m.says(m.run(contract.ExitDone, "revert", "--apply"), "The watch is removed.", "The log of stopped programs stays: "+m.log())
	if m.installed() {
		t.Fatal("the watch still runs")
	}
	if _, err := os.Stat(m.log()); err != nil {
		t.Fatalf("the log is gone: %v", err)
	}
	m.says(m.run(contract.ExitDone, "status"), "node (process 41) stopped.")
	m.run(contract.ExitDone, "apply", "--apply")
	if !m.installed() {
		t.Fatal("the watch could not be installed again")
	}
}

func TestRunawayWatchApplyUnhealthyExitsNonzero(t *testing.T) {
	t.Parallel()
	m := newWatchMac(t)
	m.run(contract.ExitDone, "apply", "--apply")
	statusPath := filepath.Join(filepath.Dir(m.log()), "watch-status.json")
	if err := os.Remove(statusPath); err != nil {
		t.Fatal(err)
	}
	r := m.run(contract.ExitFailed, "apply", "--apply")
	m.says(r, "FAIL ")
}

func TestRunawayWatchWarnsAboutALowDisk(t *testing.T) {
	t.Parallel()
	m := newWatchMac(t)
	m.free = 12.25
	m.run(contract.ExitDone, "apply", "--apply")
	m.says(m.run(contract.ExitDone, "status"), "free disk space is below the floor", "the watch never deletes anything")
}

func TestRunawayWatchJSON(t *testing.T) {
	t.Parallel()
	m := newWatchMac(t)
	validateJSON(t, compileSchema(t, "plan"), []byte(m.run(contract.ExitDone, "plan", "--json").stdout))
	validateJSON(t, compileSchema(t, "explain"), []byte(m.run(contract.ExitDone, "explain", "--json").stdout))
	status := compileSchema(t, "status")
	validateJSON(t, status, []byte(m.run(contract.ExitDone, "status", "--json").stdout))
	m.run(contract.ExitDone, "apply", "--apply", "--json")
	validateJSON(t, status, []byte(m.run(contract.ExitDone, "status", "--json").stdout))

	var doc runawayWatchReportDocument
	if err := json.Unmarshal([]byte(m.run(contract.ExitDone, "verify", "--json").stdout), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Outcome != contract.OutcomeVerified || !doc.Report.RunsNow || !doc.Report.RunsAfterSignIn || doc.Entries == nil || doc.Log != m.log() {
		t.Fatalf("verify --json: %+v", doc)
	}
}

func TestRunawayWatchExitCodes(t *testing.T) {
	t.Parallel()
	t.Run("nobody signed in", func(t *testing.T) {
		t.Parallel()
		m := newWatchMac(t)
		m.ctl.SetSignedOut(true)
		m.says(m.run(contract.ExitDone, "plan"), "A person has to do this first:", "Sign in with it at the Mac's screen")
		m.run(contract.ExitPersonMustAct, "apply", "--apply")
	})
	t.Run("file of somebody else", func(t *testing.T) {
		t.Parallel()
		m := newWatchMac(t)
		path := m.startFile()
		m.write(path, "somebody's notes", 0o600)
		m.run(contract.ExitRefused, "apply", "--apply")
		m.run(contract.ExitRefused, "revert", "--apply")
		if data, err := os.ReadFile(path); err != nil || string(data) != "somebody's notes" { //nolint:gosec // the test's own file
			t.Fatalf("the file was changed: %q, %v", data, err)
		}
	})
	t.Run("Linux", func(t *testing.T) {
		t.Parallel()
		m := newWatchMac(t)
		m.opts.RunawayWatch.OS = platform.Linux
		m.run(contract.ExitRefused, "plan")
	})
	t.Run("root", func(t *testing.T) {
		t.Parallel()
		m := newWatchMac(t)
		root := 0
		m.opts.RunawayWatch.UID = &root
		m.run(contract.ExitRefused, "apply", "--apply")
	})
	t.Run("apply flag on a reading command", func(t *testing.T) {
		t.Parallel()
		m := newWatchMac(t)
		for _, verb := range []string{"plan", "status", "verify", "explain"} {
			m.run(contract.ExitRefused, verb, "--apply")
		}
	})
	t.Run("failing launchctl", func(t *testing.T) {
		t.Parallel()
		m := newWatchMac(t)
		m.ctl.FailBootstraps(1)
		m.run(contract.ExitFailed, "apply", "--apply")
		m.run(contract.ExitDone, "apply", "--apply")
	})
}

func TestRunawayWatchReadsLimitsFromTheConfigFile(t *testing.T) {
	t.Parallel()
	m := newWatchMac(t)
	config := filepath.Join(m.root, "config.toml")
	m.write(config, "[runaway_watch]\nrole = \"desktop\"\nfree_disk_floor_gib = 40\n", 0o600)
	m.says(m.run(contract.ExitDone, "plan", "--config", config), "runaway_watch.role = desktop (yours)",
		"runaway_watch.program_memory_gib = 4 (default)", "runaway_watch.free_disk_floor_gib = 40 (yours)")
	m.write(config, "[runaway_watch]\nprogram_memory_gib = -1\n", 0o600)
	m.run(contract.ExitRefused, "plan", "--config", config)
}

func TestRunawayWatchFitsTheFloorToTheMac(t *testing.T) {
	t.Parallel()
	m := newWatchMac(t)
	m.ctl.Other(func([]string) (platform.ExecResult, bool) {
		return platform.ExecResult{Stdout: strconv.Itoa(16 << 30)}, true
	})
	m.says(m.run(contract.ExitDone, "plan"), "runaway_watch.free_memory_floor_gib = 2 (default)",
		"one eighth of the Mac's memory, at most 4 GiB. This Mac has 16 GiB of memory.")
	config := filepath.Join(m.root, "config.toml")
	m.write(config, "[runaway_watch]\nfree_memory_floor_gib = 3\n", 0o600)
	m.says(m.run(contract.ExitDone, "plan", "--config", config), "runaway_watch.free_memory_floor_gib = 3 (yours)")
}

type powerCut struct{}

// crash installs the watch and stops the run, as a power cut would, before the
// engine can close its journal: the check after the install asks for the time.
func (m *watchMac) crash() {
	m.t.Helper()
	self := m.table.Spawn()
	opts, hooks := m.as(self), *m.opts.RunawayWatch
	hooks.Now = func() time.Time { panic(powerCut{}) }
	opts.RunawayWatch = &hooks
	defer func() {
		m.table.Kill(self)
		if _, ok := recover().(powerCut); !ok {
			m.t.Fatal("the run was not interrupted")
		}
	}()
	_ = executeWithOpts(m.t, opts, rwUnit, "apply", "--apply")
}

// An interrupted install is not undone by itself. Every change waits, resume
// names what to do, and after that the same command works.
func TestRunawayWatchInterruptedInstall(t *testing.T) {
	needsNoPutBack(t)
	t.Parallel()
	m := newWatchMac(t)
	m.crash()
	if !m.installed() {
		t.Fatal("the crash came before the start of the watch")
	}
	_, pid, _ := m.ctl.Running()
	for _, verb := range []string{"apply", "revert"} {
		r := m.run(contract.ExitRecoveryBlocks, verb, "--apply")
		says(t, r.stderr, "journal/runaway-watch", "wskit resume --restore-only")
	}
	if _, now, _ := m.ctl.Running(); now != pid {
		t.Fatal("a refused command restarted the watch")
	}
	// The other parts of the account share no file with it, so they go on.
	other := recoveryJournal{
		unit: contract.UnitShell, dir: partJournalDir(m.stateDir(), contract.UnitShell),
		hostLock: filepath.Join(m.stateDir(), hostLockFileName), stateDir: m.stateDir(),
	}
	for _, locked := range []bool{false, true} {
		if err := refuseOverInterrupted(t.Context(), m.as(m.table.Spawn()), other, locked); err != nil {
			t.Fatalf("the interrupted watch keeps another part back (locked: %v): %v", locked, err)
		}
	}

	r := m.wskit(contract.ExitRefused, "resume")
	says(t, r.stderr, m.startFile()+": it was not there before the run", m.program()+": it was not there before the run",
		"launchctl bootout gui/501/"+runawaywatch.Label)
	m.ctl.Unload()
	for _, path := range []string{m.startFile(), m.programs()[0]} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	closeByHand(t, r.stderr)
	m.says(m.run(contract.ExitDone, "apply", "--apply"), "The watch is installed.")
}

// programs lists the installed watch programs.
func (m *watchMac) programs() []string {
	m.t.Helper()
	found, err := filepath.Glob(filepath.Join(m.home(), ".local", "share", "agent-workstation-kit", "runaway-watch", "*.py"))
	if err != nil {
		m.t.Fatal(err)
	}
	return found
}

func TestUndoOfTheRunawayWatch(t *testing.T) {
	t.Parallel()
	m := newWatchMac(t)
	m.run(contract.ExitDone, "apply", "--apply")
	config := filepath.Join(m.root, "config.toml")
	m.write(config, "[runaway_watch]\nfree_disk_floor_gib = 40\n", 0o600)
	m.run(contract.ExitDone, "apply", "--apply", "--config", config)

	r := m.wskit(contract.ExitDone, undoArgs...)
	m.says(r, "remove    "+m.startFile(), "remove    "+m.program(), "launchd:")
	approval := approvalValue.FindStringSubmatch(r.stdout)
	if approval == nil {
		t.Fatalf("the preview shows no approval value:\n%s", r.stdout)
	}
	m.wskit(contract.ExitDone, append(slices.Clone(undoArgs), "--apply", "--approve-plan", approval[1])...)
	if m.installed() || len(m.programs()) != 0 {
		t.Fatalf("still there after the undo: runs %t, programs %q", m.installed(), m.programs())
	}
	if _, err := os.Lstat(m.startFile()); !os.IsNotExist(err) {
		t.Fatalf("the start file is still there: %v", err)
	}
	m.says(m.wskit(contract.ExitDone, undoArgs...), "Nothing to undo")

	// After the part's own revert nothing is left to undo either.
	m.run(contract.ExitDone, "apply", "--apply")
	m.run(contract.ExitDone, "revert", "--apply")
	m.says(m.wskit(contract.ExitDone, undoArgs...), "Nothing to undo")
}

// An edit of a person stays: apply and revert refuse and name the file.
func TestRunawayWatchKeepsEdits(t *testing.T) {
	t.Parallel()
	for name, file := range map[string]func(*watchMac) string{
		"start file": (*watchMac).startFile,
		"program":    (*watchMac).program,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newWatchMac(t)
			m.run(contract.ExitDone, "apply", "--apply")
			path := file(m)
			data, err := os.ReadFile(path) //nolint:gosec // the test's own file
			if err != nil {
				t.Fatal(err)
			}
			edited := string(data) + "\n"
			m.write(path, edited, 0o600)
			for _, verb := range []string{"apply", "revert"} {
				r := m.run(contract.ExitDriftFound, verb, "--apply")
				says(t, r.stderr, path, "move it away and run the command again")
			}
			if now, err := os.ReadFile(path); err != nil || string(now) != edited { //nolint:gosec // the test's own file
				t.Fatalf("the edit is gone (err=%v)", err)
			}
			if !m.installed() {
				t.Fatal("a refused command stopped the watch")
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			m.run(contract.ExitDone, "apply", "--apply")
			m.run(contract.ExitDone, "revert", "--apply")
		})
	}
}
