package linux

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	ssTool = "/usr/bin/ss"

	noMachineFolder = "/usr/NX/bin/"
	accountsFile    = "/etc/passwd"
)

const ssUsers = "users:("

// ssUser is one process in the list of ss: ("name",pid=812,fd=4). Everybody chooses the
// name of their own program, also with quotes, brackets and new lines in it, and ss
// writes it as it is. The system cuts it after 15 bytes. The next process of a list
// begins later than that, so the longest name that fits is the whole one.
var ssUser = regexp.MustCompile(`(?s)^,?\(".{0,15}",pid=([0-9]+),fd=[0-9]+\)`)

// ConnectionReader reads the processes from /proc and the connections from ss.
type ConnectionReader struct {
	// Host runs ss. The zero value is this machine.
	Host platform.HostReader
	// ProcRoot is /proc, or a folder in tests.
	ProcRoot string
}

var _ platform.ConnectionReader = ConnectionReader{}

// Running lists every process.
func (r ConnectionReader) Running(ctx context.Context) ([]platform.RunningProcess, error) {
	inspector := &ProcessInspector{ProcRoot: r.ProcRoot}
	boot, err := inspector.BootID(ctx)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(inspector.root())
	if err != nil {
		return nil, fmt.Errorf("list the processes: %w", err)
	}
	var out []platform.RunningProcess
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("list the processes: %w", err)
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue // not a process
		}
		p, err := inspector.running(pid)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
			continue // it ended meanwhile
		}
		if err != nil {
			return nil, err
		}
		p.NoMachineServer = r.ofNoMachine(inspector, p)
		p.BootID = boot
		out = append(out, p)
	}
	return out, nil
}

// ofNoMachine reports whether p runs an installed program of the NoMachine server with
// the account of the server or as administrator. The name alone says nothing, because
// everybody can name a program so. The file alone does not either: a person can start
// the program of the server and load their own code into it, and in a container another
// file has the same path. Those processes keep the account of the person.
//
// What the system does not show proves nothing. It is no error, or a program that only
// has the name could stop the safety timer.
func (r ConnectionReader) ofNoMachine(inspector *ProcessInspector, p platform.RunningProcess) bool {
	if !slices.Contains(platform.NoMachinePrograms(), p.Name) {
		return false
	}
	if p.UID != 0 {
		text, err := r.Host.Text(accountsFile)
		if err != nil || !hasAccount(text, platform.NoMachineAccount, p.UID) {
			return false
		}
	}
	program, err := os.Readlink(filepath.Join(inspector.root(), strconv.Itoa(p.PID), "exe"))
	if err != nil {
		return false
	}
	// After an update, a server that still runs has its earlier file.
	name, ok := strings.CutPrefix(strings.TrimSuffix(program, " (deleted)"), noMachineFolder)
	return ok && slices.Contains(platform.NoMachinePrograms(), name)
}

// hasAccount reports whether the text of /etc/passwd gives the account name the number
// uid.
func hasAccount(text, name string, uid int) bool {
	for line := range strings.Lines(text) {
		if f := strings.Split(line, ":"); len(f) > 2 && f[0] == name && f[2] == strconv.Itoa(uid) {
			return true
		}
	}
	return false
}

func (p *ProcessInspector) running(pid int) (platform.RunningProcess, error) {
	out := platform.RunningProcess{ProcessIdentity: platform.ProcessIdentity{PID: pid}, UID: -1, Parent: -1}
	path := filepath.Join(p.root(), strconv.Itoa(pid), "status")
	raw, err := os.ReadFile(path) //nolint:gosec // the path is built from the proc root and a number
	if err != nil {
		return out, fmt.Errorf("read %q: %w", path, err)
	}
	for line := range strings.Lines(string(raw)) {
		key, value, _ := strings.Cut(line, ":")
		value = strings.TrimSpace(value)
		switch key {
		case statusName:
			out.Name = value
		case statusParent:
			out.Parent, err = strconv.Atoi(value)
		case statusUID:
			// The second one is the account whose rights the process uses.
			fields := strings.Fields(value)
			if len(fields) < 2 {
				err = errors.New("no account")
				break
			}
			out.UID, err = strconv.Atoi(fields[1])
		}
		if err != nil {
			return out, fmt.Errorf("read %q: %w", path, err)
		}
	}
	if out.Name == "" || out.UID < 0 || out.Parent < 0 {
		return out, fmt.Errorf("%w: %q does not describe a process", platform.ErrInvalidProcessIdentity, path)
	}
	if out.StartTime, err = p.startTime(pid); err != nil {
		return out, err
	}
	if out.Started, err = strconv.ParseInt(out.StartTime, 10, 64); err != nil {
		return out, fmt.Errorf("start time of process %d: %w", pid, err)
	}
	return out, nil
}

// Connected lists the TCP connections that are open.
func (r ConnectionReader) Connected(ctx context.Context) ([]platform.NetworkConnection, error) {
	out, err := r.Host.Tool(ctx, ssTool, "--no-header", "--tcp", "--numeric", "--processes", "state", "established")
	if err != nil {
		return nil, fmt.Errorf("%w: %w", platform.ErrSocketList, err)
	}
	var found []platform.NetworkConnection
	for out != "" {
		line, _, _ := strings.Cut(out, "\n")
		ends, _, held := strings.Cut(line, ssUsers)
		var pids []int
		if held {
			if pids, out, err = ssPIDs(out[len(ends)+len(ssUsers):]); err != nil {
				return nil, err
			}
		}
		_, out, _ = strings.Cut(out, "\n")
		fields := strings.Fields(ends)
		if len(fields) == 0 {
			continue
		}
		if len(fields) < 4 {
			return nil, fmt.Errorf("%w: ss wrote a line with %d fields", platform.ErrSocketList, len(fields))
		}
		c, err := platform.ParseConnection(fields[2], fields[3])
		if err != nil {
			return nil, fmt.Errorf("ss: %w", err)
		}
		c.PIDs = pids
		found = append(found, c)
	}
	return found, nil
}

// ssPIDs reads the processes at the beginning of text, and returns what follows them.
func ssPIDs(text string) (pids []int, rest string, err error) {
	for {
		match := ssUser.FindStringSubmatch(text)
		if match == nil {
			break
		}
		pid, err := strconv.Atoi(match[1])
		if err != nil {
			return nil, "", fmt.Errorf("%w: process %q", platform.ErrSocketList, match[1])
		}
		pids, text = append(pids, pid), text[len(match[0]):]
	}
	if len(pids) == 0 || !strings.HasPrefix(text, ")") {
		return nil, "", fmt.Errorf("%w: ss wrote a list of processes that wskit does not know", platform.ErrSocketList)
	}
	return pids, text, nil
}
