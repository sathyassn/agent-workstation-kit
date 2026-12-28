package agentplacement

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

// MemoryNote is stated with every Linux move: moving a process does not move
// the memory it already uses.
const MemoryNote = "Memory these processes already use stays charged to their old group until it is freed."

// shells are counted as agent terminals on a dedicated agent account.
var shells = []string{"bash", "zsh", "sh", "dash", "fish"}

// Group is agent work outside the ceiling that moves together: on Linux the
// processes of one cgroup, on macOS one process tree.
type Group struct {
	// Where is the cgroup path on Linux, or "nice N, pri P" on macOS.
	Where    string
	PIDs     []int
	Commands []string
}

// Report lists agent work outside the ceiling.
type Report struct {
	OS     string
	Groups []Group
}

// Summary is the one-line verify detail, with the offer to move.
func (r Report) Summary() string {
	if len(r.Groups) == 0 {
		return "All agent processes run inside the agent-work ceiling."
	}
	var pids []string
	for _, g := range r.Groups {
		for _, pid := range g.PIDs {
			pids = append(pids, strconv.Itoa(pid))
		}
	}
	where := "outside the agent-work ceiling"
	if r.OS == darwinOS {
		where = "below the agent QoS and nice level"
	}
	text := fmt.Sprintf("%d agent processes run %s (PIDs %s). You can move them now; nothing moves unless you choose to.",
		len(pids), where, strings.Join(pids, ", "))
	if r.OS == linuxOS {
		text += " " + MemoryNote
	}
	return text
}

// isAgent reports whether a command counts as agent work: an agent CLI, or
// on a dedicated agent account any shell, since that account's shells are
// agent terminals.
func (u *Unit) isAgent(command string) bool {
	command = filepath.Base(strings.TrimPrefix(command, "-"))
	if slices.Contains(u.agentCommands, command) {
		return true
	}
	return u.topology == contract.TopologySeparate && slices.Contains(shells, command)
}

// Outside lists this account's agent processes outside the ceiling: by
// cgroup path on Linux, by nice level and Mach priority on macOS. An agent
// process's descendants count with it. In the single topology only agent CLIs
// and their descendants count, so the person's own terminals are never listed.
func (u *Unit) Outside(ctx context.Context) (Report, error) {
	r := Report{OS: u.os}
	all, err := u.processes(ctx)
	if err != nil {
		return r, fmt.Errorf("list processes: %w", err)
	}
	mine := map[int]Process{}
	children := map[int][]int{}
	for _, p := range all {
		if p.UID != u.uid {
			continue
		}
		mine[p.PID] = p
		children[p.PPID] = append(children[p.PPID], p.PID)
	}
	outside := func(p Process) bool {
		if u.os == darwinOS {
			return !darwin.Placed(p.Nice, p.Priority)
		}
		return p.Cgroup != "" && !linux.InAgentWork(p.Cgroup) && !userManager(p.Cgroup)
	}
	// The sh of the shell hook, and the wrapper on Linux, only wait for a shell that
	// runs inside the ceiling. They are no work.
	var waits func(p Process) bool
	waits = func(p Process) bool {
		name := filepath.Base(p.Command)
		if name != "sh" && !isWrapper(name) || len(children[p.PID]) == 0 {
			return false
		}
		return !slices.ContainsFunc(children[p.PID], func(pid int) bool { return outside(mine[pid]) && !waits(mine[pid]) })
	}
	agent := map[int]bool{}
	var mark func(pid int)
	mark = func(pid int) {
		if agent[pid] {
			return
		}
		agent[pid] = true
		for _, c := range children[pid] {
			mark(c)
		}
	}
	for pid, p := range mine {
		if u.isAgent(p.Command) {
			mark(pid)
		}
	}
	byWhere := map[string]*Group{}
	var keys []string
	for _, p := range sortedProcesses(mine) {
		if !agent[p.PID] || !outside(p) || waits(p) {
			continue
		}
		key := p.Cgroup
		if u.os == darwinOS {
			key = "nice " + strconv.Itoa(p.Nice) + ", pri " + strconv.Itoa(p.Priority)
		}
		g, ok := byWhere[key]
		if !ok {
			g = &Group{Where: key}
			byWhere[key] = g
			keys = append(keys, key)
		}
		g.PIDs = append(g.PIDs, p.PID)
		if !slices.Contains(g.Commands, p.Command) {
			g.Commands = append(g.Commands, p.Command)
		}
	}
	for _, k := range keys {
		r.Groups = append(r.Groups, *byWhere[k])
	}
	return r, contextError(ctx)
}

// isWrapper reports whether name is the one of the wrapper. Linux keeps only the first
// 15 characters of the name of a process.
func isWrapper(name string) bool { return name == WrapperName || name == WrapperName[:15] }

// userManager reports whether a cgroup holds a service manager itself,
// which is never agent work.
func userManager(cgroup string) bool {
	return strings.HasSuffix(cgroup, "/init.scope")
}

func sortedProcesses(m map[int]Process) []Process {
	out := make([]Process, 0, len(m))
	for _, p := range m {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b Process) int { return a.PID - b.PID })
	return out
}

// MoveResult is how moving one group ended.
type MoveResult struct {
	Group Group
	Err   error
}

// Move moves the reported groups into the ceiling. It runs only when the
// person chooses it, never from Verify. On Linux each group's processes go
// into one new scope in the agent-work slice through StartTransientUnit
// (MemoryNote applies); on macOS each process gets Darwin background policy
// (taskpolicy -b -p, PRIO_DARWIN_BG) and nice 5 because Apple's taskpolicy
// does not support -c utility in -p PID mode. One group failing does not
// stop the others.
func (u *Unit) Move(ctx context.Context, r Report) ([]MoveResult, error) {
	if r.OS != u.os {
		return nil, fmt.Errorf("%w: the report is for a different platform", ErrConfig)
	}
	results := make([]MoveResult, 0, len(r.Groups))
	var errs []error
	for _, g := range r.Groups {
		if err := contextError(ctx); err != nil {
			return results, err
		}
		var err error
		if u.os == darwinOS {
			for _, pid := range g.PIDs {
				err = errors.Join(err, u.moveProcess(ctx, pid))
			}
		} else {
			err = u.moveScope(ctx, g.PIDs)
		}
		results = append(results, MoveResult{Group: g, Err: err})
		if err != nil {
			errs = append(errs, err)
		}
	}
	return results, errors.Join(errs...)
}
