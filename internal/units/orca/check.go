package orca

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
)

// CheckState is what a check found. A check that could not see the answer
// says so instead of passing.
type CheckState string

// The states of a check.
const (
	StatePass    CheckState = "pass"
	StateFail    CheckState = "fail"
	StateUnknown CheckState = "unknown"
)

// Names of the checks, in the order the report shows them.
const (
	CheckApp      contract.CheckName = "orca-app"
	CheckVersion  contract.CheckName = "orca-version"
	CheckStart    contract.CheckName = "orca-start"
	CheckWrapper  contract.CheckName = "orca-shell-wrapper"
	CheckPriority contract.CheckName = "orca-priority"
	CheckTerminal contract.CheckName = "orca-terminal"
)

// Check is one line of the report.
type Check struct {
	Name   contract.CheckName `json:"name"`
	State  CheckState         `json:"state"`
	Detail string             `json:"detail"`
}

// Report is what the unit sees of one account's Orca.
type Report struct {
	App     string  `json:"app"`
	Version string  `json:"version"`
	Checks  []Check `json:"checks"`
}

// State returns the state of one check.
func (r Report) State(name contract.CheckName) CheckState {
	for _, c := range r.Checks {
		if c.Name == name {
			return c.State
		}
	}
	return StateUnknown
}

// Outcome is verified when every check passed, stale when something the kit
// can see on disk is wrong, and deferred when a person must act or look.
func (r Report) Outcome() contract.Outcome {
	out := contract.OutcomeVerified
	for _, c := range r.Checks {
		if c.State == StatePass {
			continue
		}
		if c.State == StateFail && c.Name != CheckPriority && c.Name != CheckTerminal {
			return contract.OutcomeStale
		}
		out = contract.OutcomeDeferred
	}
	return out
}

// Check looks at the app, the start entry, the shell wrapper and the running
// processes. It changes nothing and never opens Orca's own data.
func (u *Unit) Check(ctx context.Context) (Report, error) {
	app, version, err := u.installed(ctx)
	if err != nil {
		return Report{}, err
	}
	r := Report{App: app, Version: version}
	r.Checks = append(r.Checks, u.checkApp(ctx, app), u.checkVersion(app, version))
	start, err := u.checkStart(ctx, app)
	if err != nil {
		return r, err
	}
	wrapper, err := u.checkWrapper(ctx)
	if err != nil {
		return r, err
	}
	r.Checks = append(r.Checks, start, wrapper)
	r.Checks = append(r.Checks, u.checkProcesses(ctx, app)...)
	return r, contextError(ctx)
}

func (u *Unit) checkApp(ctx context.Context, app string) Check {
	if app == "" {
		return Check{CheckApp, StateFail, "Orca is not in " + u.userFolder() + " or " + u.systemFolder}
	}
	if err := u.tools.CheckApp(ctx, app, BundleID, TeamID); err != nil {
		return Check{CheckApp, StateFail, "macOS did not confirm the maker's signature of " + app + ": " + err.Error() +
			". Run this in an ordinary terminal; an agent sandbox can hide what this check needs"}
	}
	return Check{CheckApp, StatePass, app + " is signed by its maker and accepted by macOS"}
}

func (u *Unit) checkVersion(app, version string) Check {
	switch {
	case app == "":
		return Check{CheckVersion, StateFail, "no installed version"}
	case u.version == "":
		return Check{CheckVersion, StatePass, version + " is installed; the profile names no version"}
	case version == u.version:
		return Check{CheckVersion, StatePass, version + " is installed, as the profile names"}
	}
	return Check{CheckVersion, StateFail, version + " is installed; the profile names " + u.version}
}

func (u *Unit) checkStart(ctx context.Context, app string) (Check, error) {
	edit, err := u.planStartEntry(ctx, app)
	if err != nil {
		return Check{}, err
	}
	others, err := u.otherStartEntries(ctx)
	if err != nil {
		return Check{}, err
	}
	other := strings.Join(others, ", ")
	switch {
	case edit.change.Action != contract.ActionNone:
		return Check{CheckStart, StateFail, "the start entry is not as requested: " + string(edit.change.Action) + " " + u.startEntry()}, nil
	case !u.start && other == "":
		return Check{CheckStart, StatePass, "Orca does not start by itself, as requested"}, nil
	case !u.start:
		return Check{CheckStart, StatePass, "the kit does not start Orca, as requested; another start entry names it: " + other}, nil
	case app == "":
		return Check{CheckStart, StateFail, "there is no Orca to start"}, nil
	case other != "":
		return Check{CheckStart, StateFail, "another start entry names Orca: " + other}, nil
	}
	return Check{CheckStart, StatePass, u.startEntry() + " starts Orca at the next sign-in, at normal priority"}, nil
}

// otherStartEntries lists the account's start entries that name Orca and are
// not this unit's, such as one from agent_placement.launchers or from Orca's
// own server command. It reads only the account's LaunchAgents folder. An
// entry it cannot read is left out.
func (u *Unit) otherStartEntries(ctx context.Context) ([]string, error) {
	entries, err := os.ReadDir(u.startEntries())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list start entries: %w", err)
	}
	var found []string
	for _, e := range entries {
		path := filepath.Join(u.startEntries(), e.Name())
		if path == u.startEntry() || filepath.Ext(path) != plistExt {
			continue
		}
		data, _, err := platform.ReadPlainFile(path)
		if err == nil && bytes.Contains(data, []byte("/"+appName)) {
			found = append(found, path)
		}
	}
	return found, contextError(ctx)
}

func (u *Unit) checkWrapper(ctx context.Context) (Check, error) {
	path := u.ShellWrapper()
	data, err := readFile(ctx, path)
	if err != nil {
		return Check{}, err
	}
	info, statErr := os.Lstat(path)
	switch {
	case data == nil:
		return Check{CheckWrapper, StateFail, path + " is missing"}, nil
	case !bytes.Equal(data, darwin.RenderShellWrapper(darwin.DefaultWrapperPaths())):
		return Check{CheckWrapper, StateFail, path + " is not the one of this wskit version"}, nil
	case statErr != nil || info.Mode().Perm()&0o100 == 0:
		return Check{CheckWrapper, StateFail, path + " cannot be run"}, nil
	}
	return Check{CheckWrapper, StatePass, path + " is ready"}, nil
}

func (u *Unit) checkProcesses(ctx context.Context, app string) []Check {
	unknown := func(why string) []Check {
		return []Check{{CheckPriority, StateUnknown, why}, {CheckTerminal, StateUnknown, why}}
	}
	if app == "" {
		return unknown("Orca is not installed")
	}
	procs, err := u.tools.SessionProcesses(ctx)
	if err != nil {
		return unknown("the process list cannot be read here: " + err.Error())
	}
	main, terminals := u.orcaProcesses(procs, app)
	if len(main) == 0 {
		return unknown("Orca does not run in this account")
	}
	return []Check{priorityCheck(main), terminalCheck(terminals)}
}

// orcaProcesses returns this account's Orca main processes and the shells
// Orca opened. Orca starts a shell either itself or through login(1), which
// keeps running as the shell's parent and is not a shell.
func (u *Unit) orcaProcesses(procs []darwin.SessionProcess, app string) (main, terminals []darwin.SessionProcess) {
	byPID := make(map[int]darwin.SessionProcess, len(procs))
	for _, p := range procs {
		byPID[p.PID] = p
	}
	fromOrca := func(p darwin.SessionProcess) bool { return strings.HasPrefix(p.Path, app+"/") }
	for _, p := range procs {
		if p.UID == u.uid && p.Path == filepath.Join(app, appExecutable) && !fromOrca(byPID[p.PPID]) {
			main = append(main, p)
		}
		if p.UID != u.uid || p.TTY == "" || fromOrca(p) || isLogin(p) {
			continue
		}
		parent := byPID[p.PPID]
		if isLogin(parent) {
			parent = byPID[parent.PPID]
		}
		if fromOrca(parent) {
			terminals = append(terminals, p)
		}
	}
	return main, terminals
}

func isLogin(p darwin.SessionProcess) bool {
	return filepath.Base(strings.TrimPrefix(p.Path, "-")) == "login"
}

func priorityCheck(main []darwin.SessionProcess) Check {
	for _, p := range main {
		if p.Nice > 0 || p.Priority <= darwin.AgentMaxPriority {
			return Check{CheckPriority, StateFail, "Orca (process " + strconv.Itoa(p.PID) + ") runs at a lowered priority: " + levels(p)}
		}
	}
	return Check{CheckPriority, StatePass, "Orca runs at normal priority: " + levels(main[0])}
}

// terminalCheck judges the newest terminal, because the setting reaches only
// new ones. Terminals of the same age are judged together.
func terminalCheck(terminals []darwin.SessionProcess) Check {
	if len(terminals) == 0 {
		return Check{CheckTerminal, StateUnknown, "no Orca terminal is open; open a new one in Orca and check again"}
	}
	newest := terminals[0].Age
	for _, p := range terminals {
		newest = min(newest, p.Age)
	}
	older := 0
	for _, p := range terminals {
		if darwin.Placed(p.Nice, p.Priority) {
			continue
		}
		if p.Age == newest {
			return Check{CheckTerminal, StateFail, "the newest Orca terminal (process " + strconv.Itoa(p.PID) + ", open for " +
				newest.Round(time.Second).String() + ") does not run through agent-work-shell: " + levels(p)}
		}
		older++
	}
	detail := "the newest Orca terminal runs through agent-work-shell"
	if older > 0 {
		detail += "; older terminals that do not: " + strconv.Itoa(older) + " (close them and open new ones)"
	}
	return Check{CheckTerminal, StatePass, detail}
}

func levels(p darwin.SessionProcess) string {
	return "nice " + strconv.Itoa(p.Nice) + ", priority " + strconv.Itoa(p.Priority)
}
