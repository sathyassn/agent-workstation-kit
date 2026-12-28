package platformtest

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const aptGetBin = "/usr/bin/apt-get"

// AptState is a made-up Ubuntu machine for Apt.
type AptState struct {
	// Installed are the versions of the installed packages by name.
	Installed map[string]string
	// Offered are the versions that the sources offer, newest first. Before the
	// first `apt-get update` nothing is offered unless Known is true.
	Offered map[string][]string
	Known   bool
	// Deps are the packages that apt installs too with a package, by its name.
	Deps map[string][]string
	// Configured are the versions that dpkg configured before, by name, as
	// ${Config-Version} says. An unfinished package in it is an update that was cut off.
	Configured map[string]string
	// Unfinished are packages that an earlier run left half done. `dpkg
	// --configure -a` finishes them unless Stuck is true.
	Unfinished map[string]string
	Stuck      bool
	// Files are the packages in package files, by path.
	Files map[string]platform.ExecResult
	// FailInstall ends every installation with this status after its first
	// package.
	FailInstall int
}

// Apt answers as dpkg and apt do on a made-up machine. It never touches the
// packages of the computer it runs on. Run answers the reads of a HostReader;
// Change answers the commands of a transaction.
type Apt struct {
	mu      sync.Mutex
	state   AptState
	changes []string
}

var _ platform.CommandRunner = (*Apt)(nil)

// NewApt returns an Apt with the given state.
func NewApt(state AptState) *Apt {
	state.Installed, state.Unfinished = maps.Clone(state.Installed), maps.Clone(state.Unfinished)
	if state.Installed == nil {
		state.Installed = map[string]string{}
	}
	return &Apt{state: state}
}

// Installed returns the installed packages as "name version" lines.
func (a *Apt) Installed() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var lines []string
	for _, name := range slices.Sorted(maps.Keys(a.state.Installed)) {
		lines = append(lines, name+" "+a.state.Installed[name])
	}
	return strings.Join(lines, "\n")
}

// Remove takes a package away, as another person would.
func (a *Apt) Remove(name string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.state.Installed, name)
}

// Interrupt leaves an installed package half done, as a power cut would.
func (a *Apt) Interrupt(name string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.state.Unfinished == nil {
		a.state.Unfinished = map[string]string{}
	}
	a.state.Unfinished[name] = a.state.Installed[name]
	delete(a.state.Installed, name)
}

// Changes returns every command that changed something, in order.
func (a *Apt) Changes() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.changes)
}

// Handles reports whether argv belongs to dpkg or apt.
func (a *Apt) Handles(argv []string) bool {
	return len(argv) > 0 && (strings.HasPrefix(argv[0], "/usr/bin/apt") || strings.HasPrefix(argv[0], "/usr/bin/dpkg"))
}

// Run answers a command that only reads.
func (a *Apt) Run(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	line := strings.Join(spec.Argv, " ")
	var b strings.Builder
	switch {
	case line == "/usr/bin/dpkg --print-architecture":
		b.WriteString("amd64\n")
	case len(spec.Argv) == 4 && strings.HasPrefix(line, "/usr/bin/dpkg-query -W -f=${Config-Version} "):
		b.WriteString(a.state.Configured[spec.Argv[3]])
	case strings.HasPrefix(line, "/usr/bin/dpkg-query -W "):
		for _, name := range slices.Sorted(maps.Keys(a.state.Installed)) {
			b.WriteString("installed\t" + name + "\tamd64\t" + a.state.Installed[name] + "\n")
		}
		for _, name := range slices.Sorted(maps.Keys(a.state.Unfinished)) {
			b.WriteString("half-configured\t" + name + "\tamd64\t" + a.state.Unfinished[name] + "\n")
		}
	case strings.HasPrefix(line, "/usr/bin/apt-cache madison "):
		for _, name := range spec.Argv[2:] {
			for _, version := range a.state.Offered[name] {
				if a.state.Known {
					b.WriteString("  " + name + " | " + version + " | http://archive.example.com/ubuntu made-up/main amd64 Packages\n")
				}
			}
		}
	case strings.HasPrefix(line, "/usr/bin/dpkg-deb -f ") && len(spec.Argv) == 4:
		return a.state.Files[spec.Argv[2]+" "+spec.Argv[3]], nil
	case spec.Argv[0] == aptGetBin && slices.Contains(spec.Argv, "--simulate") && slices.Contains(spec.Argv, "install"):
		chosen, status := a.resolve(spec.Argv[slices.Index(spec.Argv, "--")+1:])
		if status != 0 {
			return platform.ExecResult{ExitCode: status, Stderr: "E: the made-up apt cannot install this"}, nil
		}
		b.WriteString("NOTE: This is only a simulation!\n")
		for _, name := range slices.Sorted(maps.Keys(chosen)) {
			b.WriteString("Inst " + name + " (" + chosen[name] + " made-up [amd64])\n")
		}
	default:
		return platform.ExecResult{}, fmt.Errorf("the made-up apt does not know %q", line)
	}
	return platform.ExecResult{Stdout: b.String()}, nil
}

// Change answers a command of a transaction. It has the form of a RunFunc.
func (a *Apt) Change(_ context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	line := strings.Join(spec.Argv, " ")
	a.changes = append(a.changes, line)
	switch {
	case strings.HasPrefix(line, "/usr/bin/dpkg ") && strings.HasSuffix(line, " --configure -a"):
		if a.state.Stuck {
			return contract.CommandResult{ExitCode: 1}, nil
		}
		maps.Copy(a.state.Installed, a.state.Unfinished)
		clear(a.state.Unfinished)
	case spec.Argv[0] == aptGetBin && slices.Contains(spec.Argv, "update"):
		a.state.Known = true
	case spec.Argv[0] == aptGetBin && slices.Contains(spec.Argv, "install"):
		return contract.CommandResult{ExitCode: a.install(spec.Argv[slices.Index(spec.Argv, "--")+1:])}, nil
	default:
		return contract.CommandResult{}, fmt.Errorf("the made-up apt does not know %q", line)
	}
	return contract.CommandResult{}, nil
}

// resolve chooses what apt installs for specs, with the packages that they need. When
// one package is not offered, apt installs nothing and status is 100.
func (a *Apt) resolve(specs []string) (chosen map[string]string, status int) {
	const failed = 100
	chosen = map[string]string{}
	queue := slices.Clone(specs)
	for len(queue) > 0 {
		spec := queue[0]
		queue = queue[1:]
		if strings.HasPrefix(spec, "/") {
			name := strings.TrimSpace(a.state.Files[spec+" Package"].Stdout)
			chosen[name] = strings.TrimSpace(a.state.Files[spec+" Version"].Stdout)
			continue
		}
		name, version, _ := strings.Cut(spec, "=")
		if _, seen := chosen[name]; seen {
			continue
		}
		if version == "" && a.state.Installed[name] != "" {
			continue // apt says that it is installed already
		}
		offered := a.state.Offered[name]
		if !a.state.Known || len(offered) == 0 || (version != "" && !slices.Contains(offered, version)) {
			return nil, failed
		}
		if version == "" {
			version = offered[0]
		}
		chosen[name] = version
		queue = append(queue, a.state.Deps[name]...)
	}
	return chosen, 0
}

// install installs like apt: nothing when one package is not offered.
func (a *Apt) install(specs []string) (status int) {
	chosen, status := a.resolve(specs)
	if status != 0 {
		return status
	}
	for _, name := range slices.Sorted(maps.Keys(chosen)) {
		a.state.Installed[name] = chosen[name]
		if a.state.FailInstall != 0 {
			return a.state.FailInstall
		}
	}
	return 0
}
