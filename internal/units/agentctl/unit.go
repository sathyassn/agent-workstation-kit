package agentctl

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	wskit "github.com/sathyassn/agent-workstation-kit"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/units/accounts"
)

const (
	programPath = "/usr/local/bin/agentctl"
	// sessionPath and observePath run as the account of the agents.
	sessionPath = "/usr/local/libexec/agentctl-session"
	observePath = "/usr/local/libexec/agentctl-observe"
	policyPath  = "/usr/local/libexec/agentctl-policy"
	// targetPath tells the programs who works for whom.
	targetPath = "/etc/agentctl/target.conf"

	rulesDir = "/etc/sudoers.d"
	rulePath = rulesDir + "/60-agentctl"
	// earlierRule begins the name of the rule from the setup before wskit.
	earlierRule = "60-agentctl-"

	hostnamePath = "/etc/hostname"
	visudoTool   = "/usr/sbin/visudo"

	programMode fs.FileMode = 0o755
	textMode    fs.FileMode = 0o644
	ruleMode    fs.FileMode = 0o440

	// CheckRule is the check of the rule by the system's own tool.
	CheckRule contract.CheckName = "sudo accepts the rule"
)

// Machine is where the part runs.
type Machine struct {
	// Host is the zero value on the real machine.
	Host platform.HostReader
	// Dir is the folder of the record. Empty is the folder for administrators.
	Dir string
	// AccountsOptions returns the options of the last apply of accounts, which name who may be
	// in the two groups. Nil reads the record of accounts in the folder for administrators.
	AccountsOptions func() (in contract.Inputs, found bool, err error)
}

// accountsOptions is AccountsOptions or its default.
func (m Machine) accountsOptions() (contract.Inputs, bool, error) {
	read := m.AccountsOptions
	if read == nil {
		read = func() (contract.Inputs, bool, error) {
			return accounts.Remembered(accounts.Machine{OS: accounts.OSLinux, Accounts: linux.NewAccounts(m.Host), Host: m.Host}) //nolint:wrapcheck // wrapped below
		}
	}
	in, found, err := read()
	if err != nil {
		return contract.Inputs{}, false, fmt.Errorf("read the options of accounts: %w", err)
	}
	return in, found, nil
}

// New returns the part for this machine.
func New() (*managed.Unit, error) { return NewOn(Machine{}) }

// NewOn returns the part for m.
func NewOn(m Machine) (*managed.Unit, error) {
	u, err := managed.New(managed.Options{
		Unit: contract.UnitAgentctl, DependsOn: []contract.UnitID{contract.UnitAccounts},
		Paths:     []string{programPath, sessionPath, observePath, policyPath, targetPath, rulePath},
		Providers: []contract.StateProvider{linux.LingerProvider{Host: m.Host}}, OwnsKey: linux.IsLingerKey,
		Want: m.want, Check: m.check, Host: m.Host, Dir: m.Dir,
		// verify and status plan again with the options of the last apply and fail with each
		// reason that would stop the preview, also a login in a group that the saved options
		// of accounts do not name.
		BlockedFails: true,
	})
	if err != nil {
		return nil, fmt.Errorf("agentctl: %w", err)
	}
	return u, nil
}

func (m Machine) want(ctx context.Context, in contract.Inputs) (managed.Want, error) {
	if in.Topology == contract.TopologySingle {
		return managed.Want{Skip: "This machine has one account for everything, so nobody needs a way into another one."}, nil
	}
	agent, target, err := parseConfig(in.Config)
	if err != nil {
		return managed.Want{}, err
	}
	var w managed.Want
	if target == "" {
		if target, err = m.hostname(); err != nil {
			return managed.Want{}, err
		}
		if !targetName.MatchString(target) {
			w.Blocked = append(w.Blocked, fmt.Sprintf("The host name %q cannot be the name of this machine in the commands of agentctl. Set %s", target, ConfigKeyTarget))
		}
	}
	if err := m.people(ctx, &w, agent, target); err != nil {
		return managed.Want{}, err
	}
	if err := m.needs(&w); err != nil {
		return managed.Want{}, err
	}
	if err := m.earlier(&w); err != nil {
		return managed.Want{}, err
	}
	if w.Files, err = files(agent, target); err != nil {
		return managed.Want{}, err
	}
	w.Settings = []managed.Setting{{
		Provider: linux.LingerProvider{Host: m.Host}, Key: linux.LingerKey(agent), Value: linux.LingerOn,
		Label: "Programs of " + agent + " run without a sign-in",
	}}
	return w, nil
}

func (m Machine) hostname() (string, error) {
	text, err := m.Host.Text(hostnamePath)
	if err != nil {
		return "", fmt.Errorf("agentctl: host name: %w", err)
	}
	return strings.TrimSpace(text), nil
}

// people looks for the account and the two groups, which an administrator makes by hand.
func (m Machine) people(ctx context.Context, w *managed.Want, agent, target string) error {
	known := linux.NewAccounts(m.Host)
	_, found, err := known.Account(ctx, agent)
	if err != nil {
		return fmt.Errorf("agentctl: %w", err)
	}
	if !found {
		w.Blocked = append(w.Blocked, "There is no account "+agent+". An administrator makes it in the settings of the system, as docs/accounts.md says")
		return nil
	}
	both := true
	for _, name := range []string{accounts.OperatorsGroup(agent), accounts.ViewersGroup(agent)} {
		group, found, err := known.Group(ctx, name)
		switch {
		case err != nil:
			return fmt.Errorf("agentctl: %w", err)
		case !found:
			both = false
			w.Blocked = append(w.Blocked, "There is no group "+name+". An administrator makes it in the settings of the system, as docs/accounts.md says")
		case name != accounts.OperatorsGroup(agent):
		case len(group.Members) == 0:
			w.Notes = append(w.Notes, fmt.Sprintf("  Nobody is in %s, so nobody can work as %s. An administrator adds people to the group in the settings of the system, as docs/accounts.md says.",
				name, agent))
		default:
			// The rule for sudo gives this only after the apply.
			w.Notes = append(w.Notes, managed.ReadyNote+fmt.Sprintf("%s can work as %s without a password: agentctl shell %s", strings.Join(group.Members, ", "), agent, target))
		}
	}
	if !both {
		return nil
	}
	// The rule for sudo gives its rights to everybody in the group in effect. So the groups must
	// hold exactly the logins that the last apply of accounts named, with the check of accounts,
	// and not who is in them at this moment.
	in, saved, err := m.accountsOptions()
	if err != nil {
		return fmt.Errorf("agentctl: %w", err)
	}
	differs, err := accounts.GroupsAsOptions(ctx, accounts.Machine{OS: accounts.OSLinux, Accounts: known, Host: m.Host}, agent, in, saved)
	if err != nil {
		return fmt.Errorf("agentctl: %w", err)
	}
	w.Blocked = append(w.Blocked, differs...)
	return nil
}

// needs looks for the programs that agentctl starts.
func (m Machine) needs(w *managed.Want) error {
	for _, tool := range []string{"/usr/bin/sudo", visudoTool, "/usr/bin/tmux", "/bin/zsh"} {
		_, err := os.Stat(m.Host.Path(tool))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			w.Blocked = append(w.Blocked, tool+" is missing, and agentctl needs it. Apply packages first")
		case err != nil:
			return fmt.Errorf("agentctl: look for %s: %w", tool, err)
		}
	}
	return nil
}

// earlier names a rule from the setup before wskit. It stays, because the kit does
// not remove what it did not write.
func (m Machine) earlier(w *managed.Want) error {
	names, err := m.Host.Names(rulesDir)
	if errors.Is(err, fs.ErrPermission) {
		return fmt.Errorf("agentctl: %w: %w", managed.ErrNeedsAdministrator, err)
	}
	if err != nil {
		return fmt.Errorf("agentctl: %w", err)
	}
	for _, name := range names {
		if strings.HasPrefix(name, earlierRule) {
			w.Notes = append(w.Notes, fmt.Sprintf("  %s/%s stays as it is, also after an undo. An administrator can look at what it allows", rulesDir, name))
		}
	}
	return nil
}

// files are the programs, who works for whom, and last the rule: before the rule is
// there, nobody can use the rest.
func files(agent, target string) ([]managed.File, error) {
	owner := contract.Owner{UID: os.Geteuid(), GID: os.Getegid()}
	var out []managed.File
	for _, p := range []struct {
		path, name string
		mode       fs.FileMode
	}{
		{programPath, "agentctl", programMode}, {sessionPath, "agentctl-session", programMode},
		{observePath, "agentctl-observe", programMode}, {policyPath, "agentctl-policy", textMode},
	} {
		data, err := fs.ReadFile(wskit.AgentctlFS(), "agentctl/"+p.name)
		if err != nil {
			return nil, fmt.Errorf("agentctl: program %s: %w", p.name, err)
		}
		// Shared: the setup before wskit wrote the same files.
		out = append(out, managed.File{Path: p.path, Data: data, Mode: p.mode, Owner: &owner, Shared: true})
	}
	return append(out,
		managed.File{Path: targetPath, Data: targetFile(agent, target), Mode: textMode, Owner: &owner, Shared: true},
		managed.File{Path: rulePath, Data: rule(agent), Mode: ruleMode, Owner: &owner}), nil
}

// targetFile is read by a shell. Both names have only characters that mean nothing
// to it.
func targetFile(agent, target string) []byte {
	return fmt.Appendf(nil, `# Written by wskit (agentctl). The undo of agentctl puts back what was here.
AGENTCTL_TARGET='%s'
AGENTCTL_ACCOUNT='%s'
AGENTCTL_OPERATOR_GROUP='%s'
AGENTCTL_VIEWER_GROUP='%s'
`, target, agent, accounts.OperatorsGroup(agent), accounts.ViewersGroup(agent))
}

// rule is the rule for sudo. It names whole programs without arguments, because
// older versions of sudo-rs know no "*" there. The programs check the arguments.
// Each session gets a terminal of its own (use_pty), so a program that is left over
// cannot type into the terminal of the person.
func rule(agent string) []byte {
	operators, viewers := accounts.OperatorsGroup(agent), accounts.ViewersGroup(agent)
	return fmt.Appendf(nil, `# Written by wskit (agentctl). The undo of agentctl removes it.
# Who is in %[2]s works as %[1]s, and who is in %[3]s only watches.
# Nobody gets administrator rights here.
Defaults>%[1]s use_pty
%%%[2]s ALL=(%[1]s) NOPASSWD: %[4]s, %[5]s
%%%[3]s ALL=(%[1]s) NOPASSWD: %[5]s
`, agent, operators, viewers, sessionPath, observePath)
}

// check asks the tool of the system whether sudo can read the rule.
func (m Machine) check(ctx context.Context) ([]contract.CheckResult, error) {
	res, err := m.Host.RunTool(ctx, visudoTool, "-c", "-f", rulePath)
	if err != nil {
		return nil, fmt.Errorf("agentctl: check the rule: %w", err)
	}
	result := contract.CheckResult{Name: CheckRule, OK: res.ExitCode == 0, Detail: "yes"}
	if !result.OK {
		detail, _, _ := strings.Cut(strings.TrimSpace(res.Stderr+res.Stdout), "\n")
		result.Detail = fmt.Sprintf("no, visudo ended with status %d. %s", res.ExitCode, detail)
	}
	return []contract.CheckResult{result}, nil
}
