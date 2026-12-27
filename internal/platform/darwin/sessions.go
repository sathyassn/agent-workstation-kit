package darwin

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	lsofTool = "/usr/sbin/lsof"
	// lsofNothing is the status of lsof when no file fits the question.
	lsofNothing = 1
)

// ConnectionReader reads the processes from the kernel and the connections from
// lsof.
type ConnectionReader struct {
	// Host runs lsof. The zero value is this machine.
	Host platform.HostReader
}

// Connected lists the TCP connections that are open.
func (r ConnectionReader) Connected(ctx context.Context) ([]platform.NetworkConnection, error) {
	res, err := r.Host.RunTool(ctx, lsofTool, "-nP", "-w", "-iTCP", "-sTCP:ESTABLISHED", "-Fpn")
	if err != nil {
		return nil, fmt.Errorf("%w: %w", platform.ErrSocketList, err)
	}
	if res.ExitCode != 0 && (res.ExitCode != lsofNothing || res.Stdout != "" || strings.TrimSpace(res.Stderr) != "") {
		return nil, fmt.Errorf("%w: lsof ended with %d: %s", platform.ErrSocketList, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return parseLsof(res.Stdout)
}

// parseLsof reads lines that begin with the kind of what they say: p for a process,
// f for one of its files, and n for the two ends of the connection.
func parseLsof(out string) ([]platform.NetworkConnection, error) {
	type ends struct{ local, remote string }
	index := map[ends]int{}
	var found []platform.NetworkConnection
	pid := 0
	for line := range strings.Lines(out) {
		line = strings.TrimSuffix(line, "\n")
		if line == "" {
			continue
		}
		kind, value := line[0], line[1:]
		switch kind {
		case 'p':
			var err error
			if pid, err = strconv.Atoi(value); err != nil {
				return nil, fmt.Errorf("%w: process %q", platform.ErrSocketList, value)
			}
		case 'n':
			local, remote, ok := strings.Cut(value, "->")
			if !ok || pid == 0 {
				return nil, fmt.Errorf("%w: lsof wrote a connection without both ends or without a process", platform.ErrSocketList)
			}
			i, known := index[ends{local, remote}]
			if !known {
				c, err := platform.ParseConnection(local, remote)
				if err != nil {
					return nil, fmt.Errorf("lsof: %w", err)
				}
				i = len(found)
				index[ends{local, remote}] = i
				found = append(found, c)
			}
			found[i].PIDs = append(found[i].PIDs, pid)
		}
	}
	return found, nil
}
