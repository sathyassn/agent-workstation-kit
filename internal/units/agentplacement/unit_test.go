package agentplacement

import (
	"bytes"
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

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

const (
	userZshrc  = "# my zsh settings\nalias ll='ls -l'\n"
	userBashrc = "# ~/.bashrc: my own lines\nexport EDITOR=vi\n"
)

func boolPtr(b bool) *bool { return &b }

func TestShellHookFollowsTopology(t *testing.T) {
	for _, tc := range []struct {
		name     string
		topology contract.Topology
		hook     *bool
		want     bool
		explicit bool
	}{
		{"dedicated agent account", contract.TopologySeparate, nil, true, false},
		{"single account", contract.TopologySingle, nil, false, false},
		{"single account, selected", contract.TopologySingle, boolPtr(true), true, true},
		{"dedicated account, turned off", contract.TopologySeparate, boolPtr(false), false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, e := setupEngine(t)
			u := newUnit(t, Options{Home: home, OS: linuxOS, Topology: tc.topology, ShellHook: tc.hook})
			p := plan(t, e, u, tc.topology)
			for _, ch := range p.Changes {
				if ch.Target == u.wrapper() {
					if ch.Action != contract.ActionCreate {
						t.Fatalf("wrapper change %+v", ch)
					}
					continue
				}
				wantAction := contract.ActionNone
				if tc.want {
					wantAction = contract.ActionCreate
				}
				if ch.Action != wantAction {
					t.Fatalf("%s: action %s, want %s", filepath.Base(ch.Target), ch.Action, wantAction)
				}
			}
			if got := slices.Contains(p.NonDefaults, ConfigShellHook); got != tc.explicit {
				t.Fatalf("non-defaults %v", p.NonDefaults)
			}
			hook := u.Settings()[0]
			if hook.Default == tc.explicit || (hook.Value == "on") != tc.want {
				t.Fatalf("setting %+v", hook)
			}
			if tc.topology == contract.TopologySingle && !tc.explicit && !strings.Contains(hook.Reason, "your own shells share this account") {
				t.Fatalf("single-account reason %q", hook.Reason)
			}
		})
	}
}

func TestPlanTextStatesDefaultsAndMacGap(t *testing.T) {
	home := t.TempDir()
	mac := newUnit(t, Options{Home: home, OS: darwinOS, Topology: contract.TopologySingle})
	got := mac.PlanText()
	want := "Setting agent_placement.shell_hook = off (default). " + reasonHookSingle + "\n" +
		"Setting agent_placement.launchers = off (default). " + reasonLaunchersOff + reasonLaunchersMac + "\n" +
		"Setting agent_placement.agent_manager_shell = " + filepath.Join(home, ".local/bin/agent-work-shell") + " (default). " + reasonManagerShell + "\n" +
		"Gap agent-placement. macOS has no group memory ceiling: placement sets the utility QoS and nice 5 only.\n" +
		"Gap agent-placement. A shell started with --norc, --noprofile or -f, a shell other than zsh or bash, and a zsh whose ZDOTDIR moves its startup files are not reached by the hook.\n"
	if got != want {
		t.Fatalf("plan text:\n%s\nwant:\n%s", got, want)
	}
	linuxUnit := newUnit(t, Options{Home: home, OS: linuxOS, Topology: contract.TopologySeparate})
	if text := linuxUnit.PlanText(); strings.Contains(text, "macOS") || !strings.Contains(text, "shell_hook = on (default). "+reasonHookSeparate) {
		t.Fatalf("linux plan text:\n%s", text)
	}
}

func TestParseConfig(t *testing.T) {
	o, err := Options{}.ParseConfig(map[contract.ConfigKey]string{
		ConfigShellHook: "true", ConfigLaunchers: " editor.desktop , syncthing.service ,",
	})
	if err != nil {
		t.Fatal(err)
	}
	if o.ShellHook == nil || !*o.ShellHook || !slices.Equal(o.Launchers, []string{"editor.desktop", "syncthing.service"}) {
		t.Fatalf("options %+v", o)
	}
	if _, err := (Options{}).ParseConfig(map[contract.ConfigKey]string{ConfigShellHook: "yes please"}); !errors.Is(err, ErrConfig) {
		t.Fatalf("bad bool: %v", err)
	}
}

func TestNewRefusesBadRequests(t *testing.T) {
	home := t.TempDir()
	for _, o := range []Options{
		{Home: "relative", Topology: contract.TopologySingle},
		{Home: home, OS: "plan9", Topology: contract.TopologySingle},
		{Home: home, OS: linuxOS},
		{Home: home, OS: linuxOS, Topology: contract.TopologySingle, Launchers: []string{"../evil.desktop"}},
		{Home: home, OS: linuxOS, Topology: contract.TopologySingle, Launchers: []string{"app.exe"}},
		{Home: home, OS: linuxOS, Topology: contract.TopologySingle, Launchers: []string{"a.service", "a.service"}},
		{Home: home, OS: darwinOS, Topology: contract.TopologySingle, Launchers: []string{"/Applications/X.app"}},
	} {
		if _, err := New(o); !errors.Is(err, ErrConfig) {
			t.Errorf("New(%+v) = %v, want ErrConfig", o, err)
		}
	}
	u := newUnit(t, Options{Home: home, OS: linuxOS, Topology: contract.TopologySingle})
	if _, err := u.Plan(t.Context(), contract.Inputs{Topology: contract.TopologySeparate}); !errors.Is(err, ErrConfig) {
		t.Fatalf("topology mismatch: %v", err)
	}
	if _, err := u.Plan(t.Context(), contract.Inputs{Platform: contract.PlatformFacts{OS: darwinOS}}); !errors.Is(err, ErrConfig) {
		t.Fatalf("platform mismatch: %v", err)
	}
}

func TestApplyAndRevertKeepTheirOwnLines(t *testing.T) {
	home, e := setupEngine(t)
	write(t, filepath.Join(home, ".zshrc"), userZshrc)
	write(t, filepath.Join(home, ".bashrc"), userBashrc)
	write(t, filepath.Join(home, ".bash_profile"), "[ -f ~/.bashrc ] && . ~/.bashrc\n")
	u := newUnit(t, Options{Home: home, OS: linuxOS, Topology: contract.TopologySeparate})
	p := plan(t, e, u, contract.TopologySeparate)
	run(t, e, u, p)
	receipt := e.receipt()

	// The hook is the first thing in each startup file, and the person's
	// lines follow unchanged.
	zsh := hookBody(shellZsh, u.wrapper())
	bash := hookBody(shellBash, u.wrapper())
	assertFile(t, filepath.Join(home, ".zshrc"), blockBegin+"\n"+zsh+blockEnd+"\n"+userZshrc)
	assertFile(t, filepath.Join(home, ".bashrc"), blockBegin+"\n"+bash+blockEnd+"\n"+userBashrc)
	assertFile(t, filepath.Join(home, ".zprofile"), blockBegin+createdBlock+"\n"+zsh+blockEnd+"\n")
	assertFile(t, filepath.Join(home, ".bash_profile"), blockBegin+"\n"+bash+blockEnd+"\n[ -f ~/.bashrc ] && . ~/.bashrc\n")
	assertMissing(t, filepath.Join(home, ".profile"))
	info, err := os.Stat(u.wrapper())
	must(t, err)
	if info.Mode().Perm() != wrapperMode {
		t.Fatalf("wrapper mode %v", info.Mode())
	}
	assertFile(t, u.wrapper(), string(linux.RenderShellWrapper(linux.DefaultWrapperPaths())))

	repeat := plan(t, e, u, contract.TopologySeparate)
	for _, ch := range repeat.Changes {
		if ch.Action != contract.ActionNone {
			t.Fatalf("repeat plan has change %+v", ch)
		}
	}
	status, err := u.Status(t.Context())
	must(t, err)
	if !status.Applied || len(status.Drift) != 0 {
		t.Fatalf("status %+v", status)
	}

	// Lines the person adds after apply survive revert.
	later := "export PATH=/usr/local/bin:$PATH\n"
	appendFile(t, filepath.Join(home, ".zshrc"), later)
	undo(t, e, u, receipt)
	assertFile(t, filepath.Join(home, ".zshrc"), userZshrc+later)
	assertFile(t, filepath.Join(home, ".bashrc"), userBashrc)
	assertFile(t, filepath.Join(home, ".bash_profile"), "[ -f ~/.bashrc ] && . ~/.bashrc\n")
	assertMissing(t, filepath.Join(home, ".zprofile"))
	assertMissing(t, u.wrapper())
}

func TestTurningTheHookOffRemovesOnlyTheBlock(t *testing.T) {
	home, e := setupEngine(t)
	write(t, filepath.Join(home, ".bashrc"), userBashrc)
	on := newUnit(t, Options{Home: home, OS: linuxOS, Topology: contract.TopologySingle, ShellHook: boolPtr(true)})
	run(t, e, on, plan(t, e, on, contract.TopologySingle))
	off := newUnit(t, Options{Home: home, OS: linuxOS, Topology: contract.TopologySingle})
	run(t, e, off, plan(t, e, off, contract.TopologySingle))
	assertFile(t, filepath.Join(home, ".bashrc"), userBashrc)
	for _, name := range []string{".zshrc", ".zprofile", ".profile"} {
		assertMissing(t, filepath.Join(home, name))
	}
}

func TestRevertRefusesAnEditedBlock(t *testing.T) {
	home, e := setupEngine(t)
	write(t, filepath.Join(home, ".bashrc"), userBashrc)
	u := newUnit(t, Options{Home: home, OS: linuxOS, Topology: contract.TopologySeparate})
	run(t, e, u, plan(t, e, u, contract.TopologySeparate))
	receipt := e.receipt()
	rc := filepath.Join(home, ".bashrc")
	data, err := os.ReadFile(rc) //nolint:gosec // test file
	must(t, err)
	edited := bytes.Replace(data, []byte("-il"), []byte("-l"), 1)
	write(t, rc, string(edited))

	// The engine stops for a drift choice before the unit's own check runs;
	// the in-memory transaction reaches the unit.
	if err := e.apply(revertStep{Unit: u, receipt: receipt}, contract.Plan{Unit: u.ID()}); !errors.Is(err, ErrDrift) && !errors.Is(err, engine.ErrDriftFound) {
		t.Fatalf("revert of an edited block: %v", err)
	}
	assertFile(t, rc, string(edited))
}

func TestLinuxLaunchers(t *testing.T) {
	home, e := setupEngine(t)
	apps := t.TempDir()
	src := "[Desktop Entry]\nName=Editor\nExec=editor %F\nType=Application\n"
	write(t, filepath.Join(apps, "editor.desktop"), src)
	u := newUnit(t, Options{
		Home: home, OS: linuxOS, Topology: contract.TopologySeparate, DesktopDirs: []string{apps},
		Launchers: []string{"editor.desktop", "sync.service"},
	})
	if s := u.Settings()[1]; s.Default || s.Value != "editor.desktop, sync.service" {
		t.Fatalf("launcher setting %+v", s)
	}
	p := plan(t, e, u, contract.TopologySeparate)
	if !slices.Contains(p.NonDefaults, ConfigLaunchers) {
		t.Fatalf("non-defaults %v", p.NonDefaults)
	}
	run(t, e, u, p)
	receipt := e.receipt()
	override := filepath.Join(home, ".local/share/applications/editor.desktop")
	assertFile(t, override, "[Desktop Entry]\n"+linux.DesktopMarker+"\nName=Editor\n"+
		"Exec=/usr/bin/systemd-run --user --scope --quiet --slice=agent-work.slice -- editor %F\nType=Application\n")
	dropIn := filepath.Join(home, ".config/systemd/user/sync.service.d", dropInName)
	assertFile(t, dropIn, string(linux.RenderServiceDropIn()))

	// Dropping a launcher from the list removes its file on the next apply.
	fewer := newUnit(t, Options{
		Home: home, OS: linuxOS, Topology: contract.TopologySeparate, DesktopDirs: []string{apps},
		Launchers: []string{"sync.service"},
	})
	run(t, e, fewer, plan(t, e, fewer, contract.TopologySeparate))
	assertMissing(t, override)
	assertFile(t, dropIn, string(linux.RenderServiceDropIn()))

	undo(t, e, fewer, e.receipt())
	assertFile(t, override, "[Desktop Entry]\n"+linux.DesktopMarker+"\nName=Editor\n"+
		"Exec=/usr/bin/systemd-run --user --scope --quiet --slice=agent-work.slice -- editor %F\nType=Application\n")
	undo(t, e, u, receipt)
	assertMissing(t, override)
	assertMissing(t, dropIn)
	assertMissing(t, u.wrapper())
	for _, name := range []string{".zshrc", ".zprofile", ".profile", ".bashrc"} {
		assertMissing(t, filepath.Join(home, name))
	}
}

func TestLinuxLauncherLeavesTheirOverrideAlone(t *testing.T) {
	home, e := setupEngine(t)
	apps := t.TempDir()
	write(t, filepath.Join(apps, "editor.desktop"), "[Desktop Entry]\nExec=editor\n")
	mine := filepath.Join(home, ".local/share/applications/editor.desktop")
	must(t, os.MkdirAll(filepath.Dir(mine), 0o700))
	write(t, mine, "[Desktop Entry]\nExec=editor --my-flag\n")
	u := newUnit(t, Options{Home: home, OS: linuxOS, Topology: contract.TopologySingle, DesktopDirs: []string{apps}, Launchers: []string{"editor.desktop"}})
	if _, err := e.plan(u, contract.TopologySingle); !errors.Is(err, ErrConfig) {
		t.Fatalf("existing override: %v", err)
	}
	missing := newUnit(t, Options{Home: home, OS: linuxOS, Topology: contract.TopologySingle, DesktopDirs: []string{apps}, Launchers: []string{"absent.desktop"}})
	if _, err := e.plan(missing, contract.TopologySingle); !errors.Is(err, ErrConfig) {
		t.Fatalf("missing desktop file: %v", err)
	}
	assertFile(t, mine, "[Desktop Entry]\nExec=editor --my-flag\n")
}

func TestMacLauncherAndWrapper(t *testing.T) {
	home, e := setupEngine(t)
	exe := "/Applications/Editor.app/Contents/MacOS/Editor"
	u := newUnit(t, Options{Home: home, OS: darwinOS, Topology: contract.TopologySeparate, Launchers: []string{exe}})
	run(t, e, u, plan(t, e, u, contract.TopologySeparate))
	want, err := darwin.RenderLaunchAgent("wskit.agent-placement.editor", exe)
	must(t, err)
	agent := filepath.Join(home, "Library/LaunchAgents/wskit.agent-placement.editor.plist")
	assertFile(t, agent, string(want))
	assertFile(t, u.wrapper(), string(darwin.RenderShellWrapper(darwin.DefaultWrapperPaths())))
	if steps := u.AgentManagerSteps(); !strings.Contains(steps[3], "ps -o nice=,pri= -p $$") {
		t.Fatalf("macOS verify step %q", steps[3])
	}
	undo(t, e, u, e.receipt())
	assertMissing(t, agent)
	assertMissing(t, u.wrapper())
}

type moves struct {
	scopes [][]int
	pids   []int
}

func fakeProcs(ps ...Process) func(context.Context) ([]Process, error) {
	return func(context.Context) ([]Process, error) { return ps, nil }
}

func TestOutsideAndMoveLinux(t *testing.T) {
	uid := os.Getuid()
	otherUID := uid + 1
	uidStr := strconv.Itoa(uid)
	otherUIDStr := strconv.Itoa(otherUID)
	session := "/user.slice/user-" + uidStr + ".slice/session-3.scope"
	term := "/user.slice/user-" + uidStr + ".slice/user@" + uidStr + ".service/app.slice/app-term.scope"
	inside := "/user.slice/user-" + uidStr + ".slice/user@" + uidStr + ".service/agent.slice/agent-work.slice/run-u1.scope"
	manager := "/user.slice/user-" + uidStr + ".slice/user@" + uidStr + ".service/init.scope"
	procs := fakeProcs(
		Process{PID: 1, PPID: 0, UID: 0, Command: "systemd", Cgroup: "/init.scope"},
		Process{PID: 10, PPID: 1, UID: uid, Command: "systemd", Cgroup: manager},
		Process{PID: 20, PPID: 1, UID: uid, Command: "zsh", Cgroup: session},
		Process{PID: 21, PPID: 20, UID: uid, Command: "claude", Cgroup: session},
		Process{PID: 22, PPID: 21, UID: uid, Command: "node", Cgroup: session},
		Process{PID: 30, PPID: 1, UID: uid, Command: "bash", Cgroup: term},
		Process{PID: 40, PPID: 1, UID: uid, Command: "codex", Cgroup: inside},
		Process{PID: 50, PPID: 1, UID: otherUID, Command: "claude", Cgroup: "/user.slice/user-" + otherUIDStr + ".slice/session-9.scope"},
	)
	var m moves
	opts := Options{
		Home: t.TempDir(), OS: linuxOS, UID: &uid, Processes: procs,
		MoveScope: func(_ context.Context, pids []int) error { m.scopes = append(m.scopes, pids); return nil },
	}

	// Single account: only the agent CLI and what it started, never the
	// person's own shell or terminal.
	opts.Topology = contract.TopologySingle
	single := newUnit(t, opts)
	r, err := single.Outside(t.Context())
	must(t, err)
	if len(r.Groups) != 1 || r.Groups[0].Where != session || !slices.Equal(r.Groups[0].PIDs, []int{21, 22}) {
		t.Fatalf("single-account report %+v", r)
	}
	if !strings.Contains(r.Summary(), MemoryNote) || !strings.Contains(r.Summary(), "PIDs 21, 22") {
		t.Fatalf("summary %q", r.Summary())
	}

	// Dedicated agent account: its shells are agent terminals too.
	opts.Topology = contract.TopologySeparate
	separate := newUnit(t, opts)
	r, err = separate.Outside(t.Context())
	must(t, err)
	if len(r.Groups) != 2 || !slices.Equal(r.Groups[0].PIDs, []int{20, 21, 22}) || !slices.Equal(r.Groups[1].PIDs, []int{30}) {
		t.Fatalf("separate report %+v", r)
	}

	// Verify lists them and never moves anything.
	home, e := setupEngine(t)
	opts.Home = home
	verifying := newUnit(t, opts)
	p := plan(t, e, verifying, contract.TopologySeparate)
	must(t, e.apply(verifying, p))
	res, err := verifying.Verify(t.Context(), p)
	must(t, err)
	check := res.Checks[len(res.Checks)-1]
	if res.Outcome != contract.OutcomeVerified || check.Name != "agent-placement-outside" || check.OK ||
		!strings.Contains(check.Detail, "nothing moves unless you choose to") {
		t.Fatalf("verify %+v", res)
	}
	if len(m.scopes) != 0 {
		t.Fatalf("verify moved processes: %v", m.scopes)
	}

	results, err := separate.Move(t.Context(), r)
	must(t, err)
	if len(results) != 2 || !slices.Equal(m.scopes[0], []int{20, 21, 22}) || !slices.Equal(m.scopes[1], []int{30}) {
		t.Fatalf("moves %v", m.scopes)
	}

	// A refused move is reported per group; the others still move.
	m.scopes = nil
	refuse := opts
	refuse.MoveScope = func(_ context.Context, pids []int) error {
		m.scopes = append(m.scopes, pids)
		if pids[0] == 20 {
			return linux.ErrPlacement
		}
		return nil
	}
	results, err = newUnit(t, refuse).Move(t.Context(), r)
	if !errors.Is(err, linux.ErrPlacement) || len(results) != 2 || results[0].Err == nil || results[1].Err != nil || len(m.scopes) != 2 {
		t.Fatalf("partial failure: %v %+v", err, results)
	}
}

// The sh that the shell hook leaves behind, and the wrapper on Linux, wait for a placed
// shell. They are not listed. The same sh with work outside the ceiling is.
func TestOutsideLeavesOutWhatOnlyWaits(t *testing.T) {
	uid := os.Getuid()
	session := "/user.slice/session-3.scope"
	inside := "/user.slice/user@1.service/agent.slice/agent-work.slice/run-u1.scope"
	linuxProcs := []Process{
		{PID: 20, PPID: 1, UID: uid, Command: "sh", Cgroup: session},
		{PID: 21, PPID: 20, UID: uid, Command: "agent-work-shel", Cgroup: session},
		{PID: 22, PPID: 21, UID: uid, Command: "bash", Cgroup: inside},
	}
	macProcs := []Process{
		{PID: 20, PPID: 1, UID: uid, Command: "/bin/sh", Priority: 31},
		{PID: 22, PPID: 20, UID: uid, Command: "/bin/zsh", Nice: 5, Priority: 20},
	}
	for name, tc := range map[string]struct {
		os    string
		procs []Process
		want  []int
	}{
		"Linux":                        {linuxOS, linuxProcs, nil},
		"macOS":                        {darwinOS, macProcs, nil},
		"Linux, work beside the shell": {linuxOS, append(slices.Clone(linuxProcs), Process{PID: 30, PPID: 20, UID: uid, Command: "node", Cgroup: session}), []int{20, 30}},
		"macOS, work beside the shell": {darwinOS, append(slices.Clone(macProcs), Process{PID: 30, PPID: 20, UID: uid, Command: "node", Priority: 31}), []int{20, 30}},
		"a sh without a child":         {linuxOS, linuxProcs[:1], []int{20}},
	} {
		t.Run(name, func(t *testing.T) {
			u := newUnit(t, Options{Home: t.TempDir(), OS: tc.os, UID: &uid, Processes: fakeProcs(tc.procs...), Topology: contract.TopologySeparate})
			r, err := u.Outside(t.Context())
			must(t, err)
			var got []int
			for _, g := range r.Groups {
				got = append(got, g.PIDs...)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("outside = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestOutsideAndMoveMac(t *testing.T) {
	uid := 501
	var m moves
	u := newUnit(t, Options{
		Home: t.TempDir(), OS: darwinOS, Topology: contract.TopologySingle, UID: &uid,
		Processes: fakeProcs(
			Process{PID: 100, PPID: 1, UID: 501, Command: "zsh", Nice: 0, Priority: 31},
			Process{PID: 101, PPID: 100, UID: 501, Command: "codex", Nice: 0, Priority: 31},
			Process{PID: 102, PPID: 101, UID: 501, Command: "git", Nice: 0, Priority: 31},
			// Nice 5 alone without QoS clamping (pri 31) is still outside.
			Process{PID: 105, PPID: 1, UID: 501, Command: "grok", Nice: 5, Priority: 31},
			// Utility QoS (pri 20) + nice 5 and background (pri 4) + nice 5 are placed.
			Process{PID: 110, PPID: 1, UID: 501, Command: "claude", Nice: 5, Priority: 20},
			Process{PID: 111, PPID: 1, UID: 501, Command: "codex", Nice: 5, Priority: 4},
		),
		MoveProcess: func(_ context.Context, pid int) error { m.pids = append(m.pids, pid); return nil },
	})
	r, err := u.Outside(t.Context())
	must(t, err)
	if len(r.Groups) != 2 ||
		r.Groups[0].Where != "nice 0, pri 31" || !slices.Equal(r.Groups[0].PIDs, []int{101, 102}) ||
		r.Groups[1].Where != "nice 5, pri 31" || !slices.Equal(r.Groups[1].PIDs, []int{105}) {
		t.Fatalf("report %+v", r)
	}
	if strings.Contains(r.Summary(), MemoryNote) || !strings.Contains(r.Summary(), "below the agent QoS") {
		t.Fatalf("summary %q", r.Summary())
	}
	if _, err := u.Move(t.Context(), r); err != nil || !slices.Equal(m.pids, []int{101, 102, 105}) {
		t.Fatalf("move %v %v", err, m.pids)
	}
	if _, err := u.Move(t.Context(), Report{OS: linuxOS}); !errors.Is(err, ErrConfig) {
		t.Fatalf("cross-platform report: %v", err)
	}
}

// M1: reapply detects and repairs permission drift on an existing wrapper,
// both when content is identical (ActionSet) and when content also differs
// (ActionReplace).
func TestReapplyRepairsNonExecutableWrapper(t *testing.T) {
	t.Run("same content non-executable mode", func(t *testing.T) {
		home, e := setupEngine(t)
		u := newUnit(t, Options{Home: home, OS: linuxOS, Topology: contract.TopologySingle})
		p := plan(t, e, u, contract.TopologySingle)
		run(t, e, u, p)

		// Corrupt wrapper permissions to 0644 while keeping exact content.
		must(t, os.Chmod(u.wrapper(), 0o644)) // #nosec G302 -- testing non-executable 0644 permission drift

		// Verify detects the non-executable wrapper as stale.
		res, err := u.Verify(t.Context(), p)
		must(t, err)
		if res.Outcome != contract.OutcomeStale {
			t.Fatalf("verify after chmod 0644 = %s, want stale", res.Outcome)
		}

		// Status reports drift on the wrapper.
		status, err := u.Status(t.Context())
		must(t, err)
		if status.Applied || !slices.Contains(status.Drift, u.wrapper()) {
			t.Fatalf("status after chmod 0644 = %+v, want drift on wrapper", status)
		}

		// Plan detects mode drift as ActionSet.
		repairPlan := plan(t, e, u, contract.TopologySingle)
		if repairPlan.Changes[0].Target != u.wrapper() || repairPlan.Changes[0].Action != contract.ActionSet {
			t.Fatalf("repair plan wrapper change = %+v, want ActionSet", repairPlan.Changes[0])
		}

		// Apply repairs the wrapper mode back to 0755 and verifies clean.
		run(t, e, u, repairPlan)
		info, err := os.Stat(u.wrapper())
		must(t, err)
		if info.Mode().Perm() != wrapperMode {
			t.Fatalf("repaired wrapper mode = %o, want %o", info.Mode().Perm(), wrapperMode)
		}

		// Subsequent plan is clean ActionNone.
		again := plan(t, e, u, contract.TopologySingle)
		for _, ch := range again.Changes {
			if ch.Action != contract.ActionNone {
				t.Fatalf("repeat plan after repair has change %+v", ch)
			}
		}
	})

	t.Run("existing file different content non-executable mode", func(t *testing.T) {
		home, e := setupEngine(t)
		// An earlier run of the kit wrote other contents. A wrapper that no journal
		// knows is not replaced; see TestStatusNamesWhatNoJournalKnows.
		old := darwin.DefaultWrapperPaths()
		old.Nice = "/usr/local/bin/nice"
		earlier := newUnit(t, Options{Home: home, OS: darwinOS, Topology: contract.TopologySingle, DarwinWrapper: &old})
		run(t, e, earlier, plan(t, e, earlier, contract.TopologySingle))
		u := newUnit(t, Options{Home: home, OS: darwinOS, Topology: contract.TopologySingle})
		must(t, os.Chmod(u.wrapper(), 0o644)) // #nosec G302 -- testing non-executable 0644 existing wrapper

		p := plan(t, e, u, contract.TopologySingle)
		if p.Changes[0].Target != u.wrapper() || p.Changes[0].Action != contract.ActionReplace {
			t.Fatalf("replace plan wrapper change = %+v, want ActionReplace", p.Changes[0])
		}
		run(t, e, u, p)
		info, err := os.Stat(u.wrapper())
		must(t, err)
		if info.Mode().Perm() != wrapperMode {
			t.Fatalf("replaced wrapper mode = %o, want %o", info.Mode().Perm(), wrapperMode)
		}
		assertFile(t, u.wrapper(), string(darwin.RenderShellWrapper(darwin.DefaultWrapperPaths())))
	})
}

func TestAgentManagerHandoverGolden(t *testing.T) {
	for _, tc := range []struct {
		os, home, golden string
	}{
		{linuxOS, "/srv/accounts/agent", "handover-linux.golden"},
		{darwinOS, "/srv/accounts/agent", "handover-macos.golden"},
	} {
		u := newUnit(t, Options{Home: tc.home, OS: tc.os, Topology: contract.TopologySeparate})
		got := u.HandoverText("the target workstation", "agent")
		path := filepath.Join("..", "..", "..", "testdata", "agentplacement", tc.golden)
		if os.Getenv("UPDATE_GOLDEN") == "1" {
			must(t, os.MkdirAll(filepath.Dir(path), 0o750))
			must(t, os.WriteFile(path, []byte(got), 0o600))
		}
		want, err := os.ReadFile(path) //nolint:gosec // repository fixture
		must(t, err)
		if got != string(want) {
			t.Errorf("%s differs:\n%s", tc.golden, got)
		}
		data, err := json.Marshal(u.AgentManagerHandover("the target workstation", "agent"))
		must(t, err)
		for _, key := range []string{`"verify":{"argv":[]}`, `"status":"open"`, `"undo":"Clear the agent manager's terminal shell setting."`} {
			if !bytes.Contains(data, []byte(key)) {
				t.Errorf("hand-over JSON lacks %s: %s", key, data)
			}
		}
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	// #nosec G703 -- the path is inside the test's temporary directory.
	must(t, os.WriteFile(path, []byte(content), 0o600))
}

func appendFile(t *testing.T, path, content string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0) //nolint:gosec // test file
	must(t, err)
	_, err = f.WriteString(content)
	must(t, errors.Join(err, f.Close()))
}

func assertFile(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path) //nolint:gosec // test file
	must(t, err)
	if string(got) != want {
		t.Errorf("%s differs\ngot:  %q\nwant: %q", filepath.Base(path), got, want)
	}
}

func assertMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) { // #nosec G703 -- test file
		t.Fatalf("expected %s to be absent, got %v", filepath.Base(path), err)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestDisableHookRemovesBlockFromEveryBashLogin(t *testing.T) {
	home, e := setupEngine(t)
	profile := filepath.Join(home, ".profile")
	bashLogin := filepath.Join(home, ".bash_login")
	bashProfile := filepath.Join(home, ".bash_profile")
	write(t, profile, "# user profile\n")

	// Apply with shell_hook on: writes managed block into .profile.
	on := true
	uOn := newUnit(t, Options{Home: home, OS: linuxOS, Topology: contract.TopologySeparate, ShellHook: &on})
	run(t, e, uOn, plan(t, e, uOn, contract.TopologySeparate))
	withBlock, err := os.ReadFile(profile) //nolint:gosec // the test's own .profile
	must(t, err)
	if !strings.Contains(string(withBlock), blockBegin) {
		t.Fatalf(".profile missing hook block:\n%s", withBlock)
	}

	// User creates .bash_profile and .bash_login (with a stale block in .bash_login too).
	write(t, bashProfile, "# user bash_profile\n")
	write(t, bashLogin, string(render(hookBody(shellBash, uOn.wrapper()), false))+"# user bash_login\n")

	// Turn the shell hook off: must remove the managed block from all three files.
	off := false
	uOff := newUnit(t, Options{Home: home, OS: linuxOS, Topology: contract.TopologySeparate, ShellHook: &off})
	pOff := plan(t, e, uOff, contract.TopologySeparate)
	run(t, e, uOff, pOff)

	assertFile(t, bashProfile, "# user bash_profile\n")
	assertFile(t, bashLogin, "# user bash_login\n")
	assertFile(t, profile, "# user profile\n")
	if HookInPlace(t.Context(), home) {
		t.Fatal("HookInPlace still true after turning shell_hook off")
	}

	// Re-introducing a block in .profile while .bash_profile exists must fail Verify.
	write(t, profile, string(withBlock))
	res, err := uOff.Verify(t.Context(), pOff)
	must(t, err)
	if res.Outcome == contract.OutcomeVerified {
		t.Fatalf("Verify with leftover block in .profile = %+v, want stale/failed", res)
	}
}
