package firewall_test

import (
	"context"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/units/firewall"
)

func verifyMinimalEnv(env []string) error {
	if err := platform.CheckToolEnv(env); err != nil {
		return err
	}
	var hasPath, hasLang bool
	for _, kv := range env {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			return fmt.Errorf("malformed env entry %q", kv)
		}
		switch k {
		case "PATH":
			hasPath = true
		case "LANG":
			hasLang = true
		default:
			return fmt.Errorf("unexpected env key %q", k)
		}
	}
	if !hasPath || !hasLang {
		return fmt.Errorf("env %v must set PATH and LANG", env)
	}
	return nil
}

type fakeInterfaceLister struct {
	mu     sync.Mutex
	ifaces []firewall.NetInterface
}

func newFakeInterfaceLister(ifaces ...firewall.NetInterface) *fakeInterfaceLister {
	return &fakeInterfaceLister{ifaces: append([]firewall.NetInterface(nil), ifaces...)}
}

func (l *fakeInterfaceLister) Set(ifaces ...firewall.NetInterface) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ifaces = append([]firewall.NetInterface(nil), ifaces...)
}

func (l *fakeInterfaceLister) ListInterfaces(ctx context.Context) ([]firewall.NetInterface, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]firewall.NetInterface(nil), l.ifaces...), nil
}

// fakeUFWRunner models /usr/sbin/ufw for show added, allow and delete.
type fakeUFWRunner struct {
	mu    sync.Mutex
	rules []string
	calls [][]string
}

func newFakeUFWRunner(initialRules ...string) *fakeUFWRunner {
	return &fakeUFWRunner{rules: append([]string(nil), initialRules...)}
}

func (r *fakeUFWRunner) Rules() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.rules...)
}

func (r *fakeUFWRunner) AddRawRule(rule string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rules = append(r.rules, rule)
}

func (r *fakeUFWRunner) Calls() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([][]string, len(r.calls))
	for i, c := range r.calls {
		out[i] = append([]string(nil), c...)
	}
	return out
}

func (r *fakeUFWRunner) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	if err := ctx.Err(); err != nil {
		return platform.ExecResult{}, err
	}
	if len(spec.Argv) < 2 || spec.Argv[0] != "/usr/sbin/ufw" {
		return platform.ExecResult{}, fmt.Errorf("unexpected ufw invocation: %v", spec.Argv)
	}
	if err := verifyMinimalEnv(spec.Env); err != nil {
		return platform.ExecResult{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, append([]string(nil), spec.Argv...))
	args := spec.Argv[1:]

	if len(args) == 2 && args[0] == "show" && args[1] == "added" {
		var b strings.Builder
		b.WriteString("Added user rules (see 'ufw status' for running firewall):\n")
		for _, rule := range r.rules {
			b.WriteString(rule)
			b.WriteByte('\n')
		}
		return platform.ExecResult{Stdout: b.String()}, nil
	}

	if args[0] == "delete" && len(args) > 1 {
		target := formatUFWRule(args[1:])
		idx := slices.Index(r.rules, target)
		if idx == -1 {
			return platform.ExecResult{ExitCode: 1, Stderr: "Could not delete non-existent rule\n"}, nil
		}
		r.rules = slices.Delete(r.rules, idx, idx+1)
		return platform.ExecResult{Stdout: "Rule deleted\n"}, nil
	}

	rule := formatUFWRule(args)
	if !slices.Contains(r.rules, rule) {
		r.rules = append(r.rules, rule)
	}
	return platform.ExecResult{Stdout: "Rule added\n"}, nil
}

func formatUFWRule(args []string) string {
	parts := make([]string, 0, len(args)+1)
	parts = append(parts, "ufw")
	for i := 0; i < len(args); i++ {
		if args[i] == "comment" && i+1 < len(args) {
			parts = append(parts, "comment", "'"+args[i+1]+"'")
			i++
			continue
		}
		parts = append(parts, args[i])
	}
	return strings.Join(parts, " ")
}

// fakeSystemctlRunner models /usr/bin/systemctl for avahi-daemon with separate
// persistent (/etc) and runtime (/run) link scopes matching real systemd.
type fakeSystemctlRunner struct {
	mu              sync.Mutex
	persistentState string // "", "enabled", "masked", "static", "indirect"
	runtimeState    string // "", "enabled-runtime", "masked-runtime"
	active          bool
	calls           [][]string
}

func newFakeSystemctlRunner(enabled, active bool) *fakeSystemctlRunner {
	ps := ""
	if enabled {
		ps = "enabled"
	}
	return &fakeSystemctlRunner{persistentState: ps, active: active}
}

func newFakeSystemctlRunnerWithUnitState(unitFileState string, active bool) *fakeSystemctlRunner {
	r := &fakeSystemctlRunner{active: active}
	switch unitFileState {
	case "enabled-runtime", "masked-runtime":
		r.runtimeState = unitFileState
	case "disabled":
		// default empty persistent and runtime states
	default:
		r.persistentState = unitFileState
	}
	return r
}

func (r *fakeSystemctlRunner) effectiveUnitFileStateLocked() string {
	switch {
	case r.persistentState == "masked":
		return "masked"
	case r.runtimeState == "masked-runtime":
		return "masked-runtime"
	case r.persistentState == "enabled":
		return "enabled"
	case r.runtimeState == "enabled-runtime":
		return "enabled-runtime"
	case r.persistentState != "":
		return r.persistentState
	default:
		return "disabled"
	}
}

func (r *fakeSystemctlRunner) State() firewall.AvahiDaemonState {
	r.mu.Lock()
	defer r.mu.Unlock()
	ufs := r.effectiveUnitFileStateLocked()
	act := "inactive"
	if r.active {
		act = "active"
	}
	return firewall.AvahiDaemonState{
		Enabled:       ufs == "enabled" || ufs == "enabled-runtime",
		Active:        r.active,
		UnitFileState: ufs,
		ActiveState:   act,
	}
}

func (r *fakeSystemctlRunner) Calls() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([][]string, len(r.calls))
	for i, c := range r.calls {
		out[i] = append([]string(nil), c...)
	}
	return out
}

func (r *fakeSystemctlRunner) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	if err := ctx.Err(); err != nil {
		return platform.ExecResult{}, err
	}
	if len(spec.Argv) < 3 || len(spec.Argv) > 4 || spec.Argv[0] != "/usr/bin/systemctl" {
		return platform.ExecResult{}, fmt.Errorf("unexpected systemctl invocation: %v", spec.Argv)
	}
	if err := verifyMinimalEnv(spec.Env); err != nil {
		return platform.ExecResult{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, append([]string(nil), spec.Argv...))
	action := spec.Argv[1]
	runtimeFlag := false
	var unit string
	if len(spec.Argv) == 4 {
		if spec.Argv[2] != "--runtime" {
			return platform.ExecResult{ExitCode: 1, Stderr: "unsupported systemctl flag\n"}, nil
		}
		runtimeFlag = true
		unit = spec.Argv[3]
	} else {
		unit = spec.Argv[2]
	}
	if unit != "avahi-daemon" {
		return platform.ExecResult{ExitCode: 1, Stderr: "unknown unit\n"}, nil
	}
	switch action {
	case "is-enabled":
		ufs := r.effectiveUnitFileStateLocked()
		if ufs == "enabled" || ufs == "enabled-runtime" {
			return platform.ExecResult{Stdout: ufs + "\n"}, nil
		}
		return platform.ExecResult{ExitCode: 1, Stdout: ufs + "\n"}, nil
	case "is-active":
		if r.active {
			return platform.ExecResult{Stdout: "active\n"}, nil
		}
		return platform.ExecResult{ExitCode: 3, Stdout: "inactive\n"}, nil
	case "enable":
		if runtimeFlag {
			// Real systemd `enable --runtime` adds /run links without clearing /etc links.
			r.runtimeState = "enabled-runtime"
		} else {
			r.persistentState = "enabled"
		}
		return platform.ExecResult{}, nil
	case "disable":
		if runtimeFlag {
			if r.runtimeState == "enabled-runtime" {
				r.runtimeState = ""
			}
		} else if r.persistentState == "enabled" {
			r.persistentState = ""
		}
		return platform.ExecResult{}, nil
	case "mask":
		if runtimeFlag {
			r.runtimeState = "masked-runtime"
		} else {
			r.persistentState = "masked"
		}
		return platform.ExecResult{}, nil
	case "unmask":
		if runtimeFlag {
			if r.runtimeState == "masked-runtime" {
				r.runtimeState = ""
			}
		} else if r.persistentState == "masked" {
			r.persistentState = ""
		}
		return platform.ExecResult{}, nil
	case "start", "restart":
		ufs := r.effectiveUnitFileStateLocked()
		if ufs == "masked" || ufs == "masked-runtime" {
			return platform.ExecResult{ExitCode: 1, Stderr: "Unit avahi-daemon.service is masked.\n"}, nil
		}
		r.active = true
		return platform.ExecResult{}, nil
	case "stop":
		r.active = false
		return platform.ExecResult{}, nil
	default:
		return platform.ExecResult{ExitCode: 1, Stderr: "unsupported systemctl action\n"}, nil
	}
}

// fakeSocketFilterFWRunner models /usr/libexec/ApplicationFirewall/socketfilterfw
// and fails if pfctl or any other binary is ever called.
type fakeSocketFilterFWRunner struct {
	mu    sync.Mutex
	state firewall.AppFirewallState
	calls [][]string
}

func newFakeSocketFilterFWRunner(initial firewall.AppFirewallState) *fakeSocketFilterFWRunner {
	apps := make(map[string]string, len(initial.Apps))
	maps.Copy(apps, initial.Apps)
	initial.Apps = apps
	return &fakeSocketFilterFWRunner{state: initial}
}

func (r *fakeSocketFilterFWRunner) State() firewall.AppFirewallState {
	r.mu.Lock()
	defer r.mu.Unlock()
	apps := make(map[string]string, len(r.state.Apps))
	maps.Copy(apps, r.state.Apps)
	return firewall.AppFirewallState{
		GlobalEnabled: r.state.GlobalEnabled,
		StealthMode:   r.state.StealthMode,
		Apps:          apps,
	}
}

func (r *fakeSocketFilterFWRunner) Calls() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([][]string, len(r.calls))
	for i, c := range r.calls {
		out[i] = append([]string(nil), c...)
	}
	return out
}

func (r *fakeSocketFilterFWRunner) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	if err := ctx.Err(); err != nil {
		return platform.ExecResult{}, err
	}
	if len(spec.Argv) < 2 || spec.Argv[0] != "/usr/libexec/ApplicationFirewall/socketfilterfw" {
		return platform.ExecResult{}, fmt.Errorf("unexpected macOS firewall binary %v (pfctl is forbidden)", spec.Argv)
	}
	if err := verifyMinimalEnv(spec.Env); err != nil {
		return platform.ExecResult{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, append([]string(nil), spec.Argv...))
	args := spec.Argv[1:]

	switch args[0] {
	case "--getglobalstate":
		if r.state.GlobalEnabled {
			return platform.ExecResult{Stdout: "Firewall is enabled. (State = 1)\n"}, nil
		}
		return platform.ExecResult{Stdout: "Firewall is disabled. (State = 0)\n"}, nil
	case "--setglobalstate":
		if len(args) != 2 {
			return platform.ExecResult{ExitCode: 2}, nil
		}
		r.state.GlobalEnabled = args[1] == "on"
		return platform.ExecResult{}, nil
	case "--getstealthmode":
		if r.state.StealthMode {
			return platform.ExecResult{Stdout: "Firewall stealth mode is enabled\n"}, nil
		}
		return platform.ExecResult{Stdout: "Firewall stealth mode is disabled\n"}, nil
	case "--setstealthmode":
		if len(args) != 2 {
			return platform.ExecResult{ExitCode: 2}, nil
		}
		r.state.StealthMode = args[1] == "on"
		return platform.ExecResult{}, nil
	case "--listapps":
		var b strings.Builder
		keys := slices.Sorted(maps.Keys(r.state.Apps))
		b.WriteString("ALF: total number of apps = " + strconv.Itoa(len(keys)) + "\n")
		for i, app := range keys {
			b.WriteString(strconv.Itoa(i+1) + " : " + app + "\n")
			if r.state.Apps[app] == "block" {
				b.WriteString("   ( Block incoming connections )\n")
			} else {
				b.WriteString("   ( Allow incoming connections )\n")
			}
		}
		return platform.ExecResult{Stdout: b.String()}, nil
	case "--add":
		if len(args) != 2 {
			return platform.ExecResult{ExitCode: 2}, nil
		}
		if _, exists := r.state.Apps[args[1]]; !exists {
			r.state.Apps[args[1]] = "allow"
		}
		return platform.ExecResult{}, nil
	case "--blockapp":
		if len(args) != 2 {
			return platform.ExecResult{ExitCode: 2}, nil
		}
		r.state.Apps[args[1]] = "block"
		return platform.ExecResult{}, nil
	case "--unblockapp":
		if len(args) != 2 {
			return platform.ExecResult{ExitCode: 2}, nil
		}
		r.state.Apps[args[1]] = "allow"
		return platform.ExecResult{}, nil
	case "--remove":
		if len(args) != 2 {
			return platform.ExecResult{ExitCode: 2}, nil
		}
		delete(r.state.Apps, args[1])
		return platform.ExecResult{}, nil
	default:
		return platform.ExecResult{ExitCode: 2, Stderr: "unknown socketfilterfw flag\n"}, nil
	}
}

// simpleTx is an in-process contract.Tx for direct unit tests under a temp root.
type simpleTx struct {
	root   string
	events []contract.Event
}

var _ contract.Tx = (*simpleTx)(nil)

func (t *simpleTx) real(path string) string {
	return filepath.Join(t.root, strings.TrimPrefix(path, "/"))
}

func (t *simpleTx) WriteFile(_ context.Context, path string, data []byte, perm fs.FileMode, _ contract.Owner) error {
	target := t.real(path)
	if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
		return err
	}
	return os.WriteFile(target, data, perm)
}

func (t *simpleTx) RenderTemplate(context.Context, string, contract.TemplateID, contract.TemplateVars, fs.FileMode, contract.Owner) error {
	return nil
}

func (t *simpleTx) EnsureBlock(context.Context, string, contract.ManagedBlock) error { return nil }
func (t *simpleTx) RemoveBlock(context.Context, string, contract.BlockID) error      { return nil }

func (t *simpleTx) Remove(_ context.Context, path string) error {
	err := os.Remove(t.real(path))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func (t *simpleTx) Package(context.Context, contract.PackageState) error     { return nil }
func (t *simpleTx) Service(context.Context, contract.ServiceState) error     { return nil }
func (t *simpleTx) UserGroup(context.Context, contract.UserGroupState) error { return nil }
func (t *simpleTx) Check(context.Context, contract.CheckSpec) (contract.CheckResult, error) {
	return contract.CheckResult{}, nil
}

func (t *simpleTx) Emit(e contract.Event) { t.events = append(t.events, e) }

func (t *simpleTx) SetState(ctx context.Context, p contract.StateProvider, key contract.StateKey, want contract.State) error {
	return p.Write(ctx, key, want)
}

func (t *simpleTx) Run(context.Context, contract.Command) (contract.CommandResult, error) {
	return contract.CommandResult{}, nil
}
