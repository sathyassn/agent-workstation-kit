package linux

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	loginctlTool    = "/usr/bin/loginctl"
	lingerDir       = "/var/lib/systemd/linger"
	lingerKeyPrefix = "linger:"
	processTool     = "/bin/ps"
	// tmuxServer is the name of the program that holds the sessions of tmux.
	tmuxServer = "tmux: server"

	// LingerOn is the value of an account whose programs run without a sign-in.
	// Otherwise the key has no value.
	LingerOn = "on"
)

var (
	lingerAccount = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,127}$`)
	// errOneAccount answers the two methods that would take every account back.
	errOneAccount = errors.New("this is put back for one account at a time, which package managed does")
)

// LingerKey is the key of the account name.
func LingerKey(name string) contract.StateKey { return contract.StateKey(lingerKeyPrefix + name) }

// IsLingerKey reports whether key is one of LingerProvider.
func IsLingerKey(key contract.StateKey) bool {
	_, err := lingerName(key)
	return err == nil
}

func lingerName(key contract.StateKey) (string, error) {
	name, ok := strings.CutPrefix(string(key), lingerKeyPrefix)
	if !ok || !lingerAccount.MatchString(name) {
		return "", fmt.Errorf("%w: %q", platform.ErrStateKeyNotFound, key)
	}
	return name, nil
}

// LingerProvider says for which accounts systemd starts the user manager with the
// machine (loginctl enable-linger). Their programs then run without a sign-in.
type LingerProvider struct {
	// Host reads the machine. The commands of a change run inside the transaction.
	Host platform.HostReader
}

var (
	_ contract.StateProvider = LingerProvider{}
	_ platform.Remover       = LingerProvider{}
)

// Name returns contract.ProviderLinger.
func (LingerProvider) Name() contract.StateProviderName { return contract.ProviderLinger }

func (p LingerProvider) on(name string) (bool, error) {
	_, on, err := p.Host.File(lingerDir + "/" + name)
	if err != nil {
		return false, fmt.Errorf("programs of %s without a sign-in: %w", name, err)
	}
	return on, nil
}

// Read returns LingerOn or platform.ErrStateNotSet.
func (p LingerProvider) Read(_ context.Context, key contract.StateKey) (contract.State, error) {
	name, err := lingerName(key)
	if err != nil {
		return contract.State{}, err
	}
	on, err := p.on(name)
	if err != nil {
		return contract.State{}, err
	}
	if !on {
		return contract.State{}, fmt.Errorf("%s: %w", key, platform.ErrStateNotSet)
	}
	return contract.State{Value: LingerOn}, nil
}

// Write accepts LingerOn only.
func (p LingerProvider) Write(ctx context.Context, key contract.StateKey, want contract.State) error {
	if want.Value != LingerOn {
		return fmt.Errorf("%w: %s is %s or has no value", platform.ErrInvalidStateValue, key, LingerOn)
	}
	return p.change(ctx, key, "enable-linger", true)
}

// Unset turns it off. systemd then stops the programs of the account that no
// sign-in holds.
func (p LingerProvider) Unset(ctx context.Context, key contract.StateKey) error {
	return p.change(ctx, key, "disable-linger", false)
}

func (p LingerProvider) change(ctx context.Context, key contract.StateKey, verb string, want bool) error {
	name, err := lingerName(key)
	if err != nil {
		return err
	}
	on, err := p.on(name)
	if err != nil || on == want {
		return err
	}
	r := p.Host
	if inside := platform.CommandRunnerFromContext(ctx); inside != nil {
		r.Runner = inside
	}
	if _, err := r.Tool(ctx, loginctlTool, verb, name); err != nil {
		return fmt.Errorf("programs of %s without a sign-in: %w", name, err)
	}
	if on, err = p.on(name); err != nil {
		return err
	}
	if on != want {
		return fmt.Errorf("%w: %s did not change", platform.ErrProviderCommandFailed, key)
	}
	return nil
}

// CanGo asks for the end of the tmux sessions first, because turning it off stops
// them.
func (p LingerProvider) CanGo(ctx context.Context, key contract.StateKey, _ []contract.StateKey) (stays, first string, err error) {
	name, err := lingerName(key)
	if err != nil {
		return "", "", err
	}
	accounts, _, err := readAccounts(p.Host)
	if err != nil {
		return "", "", err
	}
	out, err := p.Host.Tool(ctx, processTool, "-A", "-o", "uid=", "-o", "comm=")
	if err != nil {
		return "", "", fmt.Errorf("look for running programs: %w", err)
	}
	for _, account := range accounts {
		if account.Name != name {
			continue
		}
		for line := range strings.Lines(out) {
			uid, program, _ := strings.Cut(strings.TrimSpace(line), " ")
			if uid == strconv.Itoa(account.UID) && strings.HasPrefix(strings.TrimSpace(program), tmuxServer) {
				return "", fmt.Sprintf("The undo stops the sessions of %s. End them first: agentctl status shows them, and agentctl stop ends one. "+
					"Then run the same command again.", name), nil
			}
		}
	}
	return "", "", nil
}

// Snapshot is not offered: package managed puts each account back by itself.
func (LingerProvider) Snapshot(context.Context) (contract.Snapshot, error) {
	return contract.Snapshot{}, errOneAccount
}

// Restore is not offered, for the same reason.
func (LingerProvider) Restore(context.Context, contract.Snapshot) error { return errOneAccount }
