package linux

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// Files of a NoMachine server. The maker names them in the guide DT07X00336.
const (
	NoMachineServerConfig = "/usr/NX/etc/server.cfg"
	NoMachineNodeConfig   = "/usr/NX/etc/node.cfg"
	noMachineProgram      = "/etc/NX/nxserver"
	// noMachineUnit is not in the guide of the maker. A machine on which systemd does
	// not know it is refused.
	noMachineUnit = "nxserver.service"

	noMachinePortKey  = "NXTCPPort"
	noMachineMainPort = 4000
)

// ErrNoMachineConfig reports a file of the server that the kit does not understand.
var ErrNoMachineConfig = errors.New("the settings of NoMachine are not as the kit knows them")

// NoMachine reads a NoMachine server that a person installed. It changes nothing.
type NoMachine struct {
	// Host is the machine. Its zero value is this one.
	Host platform.HostReader
}

// NoMachineState is one look at the server.
type NoMachineState struct {
	// Installed is false also when only the client of NoMachine is there.
	Installed bool
	// Package is the name and the version of the package, or empty if dpkg has none.
	Package string
	// Known says that systemd knows the service, and Running that it runs.
	Known, Running bool
	// Masked says that somebody blocked the service. The earlier setup of the kit does
	// that when it installs a server.
	Masked bool
	Port   uint16
	// Server and Node are the texts of the two files. Do not print them, because they
	// can hold addresses.
	Server, Node string
}

// Look reads the server.
func (n NoMachine) Look(ctx context.Context) (NoMachineState, error) {
	s := NoMachineState{Port: noMachineMainPort}
	_, there, err := n.Host.File(noMachineProgram)
	if err != nil || !there {
		return s, err //nolint:wrapcheck // it names the file
	}
	s.Installed = true
	for path, text := range map[string]*string{NoMachineServerConfig: &s.Server, NoMachineNodeConfig: &s.Node} {
		if _, there, err := n.Host.File(path); err != nil {
			return s, fmt.Errorf("read the settings of NoMachine: %w", err)
		} else if !there {
			return s, fmt.Errorf("%w: %s is missing", ErrNoMachineConfig, path)
		}
		if *text, err = n.Host.Text(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return s, fmt.Errorf("read the settings of NoMachine: %w", err)
		}
	}
	if value := NoMachineValue(s.Server, noMachinePortKey); value != "" {
		port, err := strconv.ParseUint(value, 10, 16)
		if err != nil || port == 0 {
			return s, fmt.Errorf("%w: %s is not a port", ErrNoMachineConfig, noMachinePortKey)
		}
		s.Port = uint16(port)
	}
	out, err := n.Host.Tool(ctx, systemctlTool, "--no-pager", cmdShow, "--property=LoadState,ActiveState", noMachineUnit)
	if err != nil {
		return s, fmt.Errorf("ask about the service of NoMachine: %w", err)
	}
	for line := range strings.Lines(out) {
		switch strings.TrimSpace(line) {
		case "LoadState=loaded":
			s.Known = true
		case "LoadState=" + ServiceBlocked:
			s.Masked = true
		case "ActiveState=" + unitActiveWord:
			s.Running = true
		}
	}
	s.Package, err = n.packageName(ctx)
	return s, err
}

// packageName asks dpkg. It ends with an error when it knows no such package, and that
// is no error here: the maker also offers an archive.
func (n NoMachine) packageName(ctx context.Context) (string, error) {
	res, err := n.Host.RunTool(ctx, dpkgQueryTool, "-W", "-f", "${db:Status-Abbrev} ${Package} ${Version}\n", "nomachine*")
	if err != nil {
		return "", fmt.Errorf("ask about the package of NoMachine: %w", err)
	}
	var names []string
	for line := range strings.Lines(res.Stdout) {
		if words := strings.Fields(line); len(words) == 3 && words[0] == "ii" {
			names = append(names, words[1]+" "+words[2])
		}
	}
	return strings.Join(names, ", "), nil
}

// NoMachineValue returns the value of name in a file of NoMachine, or "". Each line is a
// name, a space and a value.
func NoMachineValue(text, name string) string {
	for line := range strings.Lines(text) {
		if words := strings.Fields(line); len(words) > 1 && words[0] == name {
			return strings.Join(words[1:], " ")
		}
	}
	return ""
}

// SettleNoMachine is the command that makes a running server read its files. It ends
// the connections to the remote desktop. A server that is stopped stays so.
func SettleNoMachine() []string {
	return []string{firewallShell, "-c", restartScript, "sh", systemctlTool, noMachineUnit}
}
