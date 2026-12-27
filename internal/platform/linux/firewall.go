package linux

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// Keys of the provider UFW, together with those of UFWOpening.
const (
	// UFWKeyOn is whether UFW is turned on, now and after a restart.
	UFWKeyOn contract.StateKey = "ufw.on"
	// UFWKeyBoot is whether systemd loads UFW when the machine starts. Without it,
	// a firewall that is on is gone after a restart.
	UFWKeyBoot contract.StateKey = "ufw.boot"
	// UFWKeyIncoming and UFWKeyRouted are what happens without a rule.
	UFWKeyIncoming contract.StateKey = "ufw.incoming"
	UFWKeyRouted   contract.StateKey = "ufw.routed"
	// AvahiKeyRunning and AvahiKeyBoot are for the service and the socket of Avahi
	// together. systemd starts, stops and enables them together too.
	AvahiKeyRunning contract.StateKey = "avahi.running"
	AvahiKeyBoot    contract.StateKey = "avahi.boot"
)

// Values of the keys, apart from the policies.
const (
	FirewallOn  = "on"
	FirewallOff = "off"

	// RuleOfKit is the value of an opening that the kit wrote, and RuleOfOthers of
	// one that somebody else wrote or changed. Only the first can be written.
	RuleOfKit    = "written by wskit"
	RuleOfOthers = "written by somebody else"

	AvahiRunning = "running"
	// AvahiWaiting has only the socket, which starts the service for the first
	// program that asks.
	AvahiWaiting = "waiting"
	AvahiStopped = "stopped"
	// ServiceMixed and ServiceBlocked are states that the kit only reads.
	ServiceMixed   = "partly on"
	ServiceBlocked = "masked"
)

// AvahiConfig is the file of Avahi.
const AvahiConfig = "/etc/avahi/avahi-daemon.conf"

const (
	ufwConfig   = "/etc/ufw/ufw.conf"
	ufwDefaults = "/etc/default/ufw"
	ufwRules    = "/etc/ufw/user.rules"
	ufwInit     = "/usr/lib/ufw/ufw-init"
	ufwUnit     = "ufw.service"

	avahiProgram = "/usr/sbin/avahi-daemon"
	avahiService = "avahi-daemon.service"
	avahiSocket  = "avahi-daemon.socket"

	sshService = "ssh.service"
	sshSocket  = "ssh.socket"

	networkFolder    = "/sys/class/net"
	ipv6Folder       = "/proc/sys/net/ipv6"
	ipv6Addresses    = "/proc/net/if_inet6"
	firewallShell    = "/bin/sh"
	unitActiveWord   = "active"
	unitStartingWord = "activating"
	unitReloadWord   = "reloading"

	ufwWorksLine = "Status: active"
	ufwYes       = "yes"

	flagNoAsking = "--no-ask-password"
)

// Errors of the provider.
var (
	// ErrFirewallNotChanged reports a change that the system accepted and that the
	// next look does not show.
	ErrFirewallNotChanged = errors.New("the firewall did not change")
	// ErrRuleOfOthers reports a rule of somebody else in the place of one of the
	// kit.
	ErrRuleOfOthers = errors.New("somebody else wrote a rule for the same port and network")
)

// settleScript makes the loaded rules fit the files of UFW, for a command of UFW that
// was cut off. $1 is ufw-init, $2 the file with ENABLED, and $3 iptables.
//
// `ufw reload` is not used. It writes "off" into that file and then "on", so a cut
// between the two would leave the machine without a firewall.
const settleScript = `init=$1 file=$2 tables=$3
[ -x "$init" ] || exit 0
if grep -Eqi '^ENABLED="?yes"?$' "$file"; then exec "$init" force-reload; fi
"$tables" -n -L ufw-user-input >/dev/null 2>&1 || exit 0
exec "$init" force-stop`

// restartScript restarts a unit that runs. $1 is systemctl.
const restartScript = `if "$1" is-active --quiet "$2"; then exec "$1" --no-ask-password restart "$2"; fi`

// SettleUFW is the command that loads the rules again. Connections that are open stay
// open. It can run twice.
func SettleUFW() []string {
	return []string{firewallShell, "-c", settleScript, "sh", ufwInit, ufwConfig, "/usr/sbin/iptables"}
}

// SettleAvahi is the command after a change of AvahiConfig. Avahi reads that file only
// when it starts. It does nothing while Avahi is stopped.
func SettleAvahi() []string {
	return []string{firewallShell, "-c", restartScript, "sh", systemctlTool, avahiService}
}

// UFW reads and changes the firewall of Ubuntu and the service that answers names in
// the local network (Avahi). It changes UFW only with its own command. Every rule that
// it writes has a comment, so it never takes the rule of a person for one of the kit.
type UFW struct {
	// Host is the machine. Its zero value is this one.
	Host platform.HostReader
}

var (
	_ contract.StateProvider = UFW{}
	_ platform.Unsetter      = UFW{}
)

// Name returns contract.ProviderUFW.
func (UFW) Name() contract.StateProviderName { return contract.ProviderUFW }

// Keys are all keys without those of the openings, which hold a name.
func (UFW) Keys() []contract.StateKey {
	return []contract.StateKey{UFWKeyOn, UFWKeyBoot, UFWKeyIncoming, UFWKeyRouted, AvahiKeyRunning, AvahiKeyBoot}
}

// UFWState is one look at the firewall.
type UFWState struct {
	Installed bool
	// On is what the file of UFW says, and Loaded whether the rules work now.
	On, Loaded bool
	// Boot is on, off, or the word of systemd for a state that the kit does not
	// change.
	Boot string
	// Incoming, Outgoing and Routed are what happens without a rule.
	Incoming, Outgoing, Routed string
	// IPv6 says that UFW has each rule a second time for IPv6.
	IPv6 bool
	// WithoutIPv6 says that somebody set UFW to leave IPv6 alone, although the system
	// has it. HasIPv6 says that a network of this machine has an address for it.
	WithoutIPv6, HasIPv6 bool
	// Rules are in the order in which UFW looks at them.
	Rules []UFWRule

	status string // of `ufw status`
}

// AvahiState is how Avahi is. Boot is on, off, ServiceMixed or ServiceBlocked.
type AvahiState struct {
	Installed     bool
	Running, Boot string
}

// Look reads the firewall. Reading the rules needs administrator rights.
func (u UFW) Look(ctx context.Context) (UFWState, error) {
	s := UFWState{}
	var err error
	if s.Installed, err = u.there(ufwTool); err != nil || !s.Installed {
		return s, err
	}
	if s.On, err = u.on(); err != nil {
		return s, err
	}
	for name, policy := range map[string]*string{"INPUT": &s.Incoming, "OUTPUT": &s.Outgoing, "FORWARD": &s.Routed} {
		if *policy, err = u.policy(name); err != nil {
			return s, err
		}
	}
	if s.Rules, err = u.rules(ctx); err != nil {
		return s, err
	}
	if err = u.ipv6(&s); err != nil {
		return s, err
	}
	unit, err := u.unit(ctx, ufwUnit)
	if err != nil {
		return s, err
	}
	s.Boot = unit.boot
	loaded, err := u.ask(ctx, ufwTool, "status")
	if err != nil {
		return s, err
	}
	s.status = loaded
	first, _, _ := strings.Cut(strings.TrimSpace(loaded), "\n")
	switch strings.TrimSpace(first) {
	case ufwWorksLine:
		s.Loaded = true
	case "Status: inactive":
	default:
		return s, fmt.Errorf("%w: it does not say whether it is active", ErrUFWOutput)
	}
	return s, nil
}

// Avahi reads how the service of Avahi is.
func (u UFW) Avahi(ctx context.Context) (AvahiState, error) {
	a := AvahiState{Running: AvahiStopped, Boot: FirewallOff}
	var err error
	if a.Installed, err = u.there(avahiProgram); err != nil || !a.Installed {
		return a, err
	}
	service, err := u.unit(ctx, avahiService)
	if err != nil {
		return a, err
	}
	socket, err := u.unit(ctx, avahiSocket)
	if err != nil {
		return a, err
	}
	switch {
	case service.active:
		a.Running = AvahiRunning
	case socket.active:
		a.Running = AvahiWaiting
	}
	switch {
	case service.boot == unitStateMasked || socket.boot == unitStateMasked:
		a.Boot = ServiceBlocked
	case service.boot == FirewallOn && socket.boot == FirewallOn:
		a.Boot = FirewallOn
	case service.boot != FirewallOff || socket.boot != FirewallOff:
		a.Boot = ServiceMixed
	}
	return a, nil
}

// SSHServer reports whether the SSH server of Ubuntu takes connections.
func (u UFW) SSHServer(ctx context.Context) (bool, error) {
	for _, name := range []string{sshService, sshSocket} {
		unit, err := u.unit(ctx, name)
		if err != nil || unit.active {
			return unit.active, err
		}
	}
	return false, nil
}

// LocalNetworks are the interfaces of the network cards of this machine, sorted. It
// leaves out what programs add, such as the private network and those of containers.
func (u UFW) LocalNetworks() ([]string, error) {
	names, err := u.Host.Names(networkFolder)
	if err != nil {
		return nil, fmt.Errorf("list the network interfaces: %w", err)
	}
	var cards []string
	for _, name := range names {
		card, err := u.there(networkFolder + "/" + name + "/device")
		if err != nil {
			return nil, err
		}
		if card && ValidInterface(name) {
			cards = append(cards, name)
		}
	}
	return cards, nil
}

// Works reports what is missing for o in the firewall that is loaded now. It is empty
// when everything that o opens gets in.
func (s UFWState) Works(o UFWOpening) string {
	switch rule, found := FirstRule(s.Rules, o); {
	case found && !rule.LetsIn():
		return "an earlier rule can stop it: " + rule.Text()
	case !found && s.Incoming != UFWAllow:
		return "no rule lets it in"
	case !s.Loaded:
		return "UFW is not active"
	case found && rule.Same(o) && s.IPv6 && !s.lists(o, "(v6)"):
		return "UFW has the rule only for IPv4"
	case found && rule.Same(o) && !s.lists(o, ""):
		return "UFW has the rule only for IPv6"
	}
	return ""
}

// lists looks for o in the table of `ufw status`, which shows the rules for IPv4 and
// IPv6 apart. `ufw show added` does not.
func (s UFWState) lists(o UFWOpening, family string) bool {
	begin := strings.Fields(strconv.Itoa(int(o.Port)) + "/" + o.Protocol + " " + family + " on " + o.Interface)
	for line := range strings.Lines(s.status) {
		if words := strings.Fields(line); len(words) > len(begin) && slices.Equal(words[:len(begin)], begin) {
			return true
		}
	}
	return false
}

func (u UFW) there(path string) (bool, error) {
	_, err := os.Lstat(u.Host.Path(path))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("look for %s: %w", path, err)
	}
	return true, nil
}

// run runs a command that changes something, inside the transaction if there is one.
func (u UFW) run(ctx context.Context, argv ...string) error {
	host := u.Host
	if inside := platform.CommandRunnerFromContext(ctx); inside != nil {
		host.Runner = inside
	}
	if _, err := host.Tool(ctx, argv...); err != nil {
		return fmt.Errorf("firewall: %w", err)
	}
	return nil
}

// ask runs a command that only reads, and never inside the transaction. The journal
// keeps the output of every command there, and the rules of a person can name addresses.
func (u UFW) ask(ctx context.Context, argv ...string) (string, error) {
	out, err := u.Host.Tool(ctx, argv...)
	if err != nil {
		return "", fmt.Errorf("firewall: %w", err)
	}
	return out, nil
}

// assigned reads NAME=value out of a file of shell variables. The last one counts.
func (u UFW) assigned(path, name string) (string, error) {
	text, err := u.Host.Text(path)
	if err != nil {
		return "", fmt.Errorf("read the settings of UFW: %w", err)
	}
	value := ""
	for line := range strings.Lines(text) {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), name+"="); ok {
			value = strings.ToLower(strings.Trim(rest, `"'`))
		}
	}
	return value, nil
}

func (u UFW) on() (bool, error) {
	value, err := u.assigned(ufwConfig, "ENABLED")
	return value == ufwYes, err
}

func (u UFW) policy(chain string) (string, error) {
	value, err := u.assigned(ufwDefaults, "DEFAULT_"+chain+"_POLICY")
	if err != nil {
		return "", err
	}
	switch value {
	case "accept":
		return UFWAllow, nil
	case "drop":
		return UFWDeny, nil
	case "reject":
		return UFWReject, nil
	}
	return "", fmt.Errorf("%w: %s has no policy for %s", ErrUFWOutput, ufwDefaults, chain)
}

func (u UFW) ipv6(s *UFWState) error {
	there, err := u.there(ipv6Folder)
	if err != nil || !there {
		return err
	}
	wanted, err := u.assigned(ufwDefaults, "IPV6")
	if err != nil {
		return err
	}
	s.IPv6, s.WithoutIPv6 = wanted == ufwYes, wanted != ufwYes
	list, err := u.Host.Text(ipv6Addresses)
	if err != nil {
		return fmt.Errorf("look for addresses of IPv6: %w", err)
	}
	// Each line has the address first and the network interface last.
	for line := range strings.Lines(list) {
		if words := strings.Fields(line); len(words) > 1 && words[len(words)-1] != "lo" {
			s.HasIPv6 = true
		}
	}
	return nil
}

func (u UFW) rules(ctx context.Context) ([]UFWRule, error) {
	// ufw says "you need to be root" and nothing more. The file says it as an error
	// that the caller knows.
	if _, err := u.Host.Text(ufwRules); err != nil {
		return nil, fmt.Errorf("read the rules of UFW: %w", err)
	}
	out, err := u.ask(ctx, ufwTool, "show", "added")
	if err != nil {
		return nil, err
	}
	return parseUFWRules(out)
}

type unitNow struct {
	boot   string
	active bool
}

func (u UFW) unit(ctx context.Context, name string) (unitNow, error) {
	out, err := u.ask(ctx, systemctlTool, "--no-pager", "show", "--property=UnitFileState,ActiveState", name)
	if err != nil {
		return unitNow{}, err
	}
	var now unitNow
	said := false
	for line := range strings.Lines(out) {
		key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch key {
		case "UnitFileState":
			now.boot = value
		case "ActiveState":
			now.active, said = value == unitActiveWord || value == unitReloadWord || value == unitStartingWord, true
		}
	}
	if !said {
		return unitNow{}, fmt.Errorf("%w: systemctl does not say how %s is", platform.ErrProviderCommandFailed, name)
	}
	switch now.boot {
	case unitStateEnabled:
		now.boot = FirewallOn
	case "", "disabled":
		now.boot = FirewallOff
	}
	return now, nil
}

// Read returns the value of key. After somebody removed UFW or Avahi, everything reads
// as off, so an undo is complete.
func (u UFW) Read(ctx context.Context, key contract.StateKey) (contract.State, error) {
	value, err := u.read(ctx, key)
	if err != nil {
		return contract.State{}, err
	}
	return contract.State{Value: value}, nil
}

func (u UFW) read(ctx context.Context, key contract.StateKey) (string, error) {
	if key == AvahiKeyRunning || key == AvahiKeyBoot {
		a, err := u.Avahi(ctx)
		if key == AvahiKeyBoot {
			return a.Boot, err
		}
		return a.Running, err
	}
	installed, err := u.there(ufwTool)
	if err != nil {
		return "", err
	}
	switch key {
	case UFWKeyOn:
		on, err := u.on()
		return onOff(on && installed), err
	case UFWKeyBoot:
		unit, err := u.unit(ctx, ufwUnit)
		return unit.boot, err
	case UFWKeyIncoming, UFWKeyRouted:
		if !installed {
			return UFWDeny, nil // as UFW comes from its maker
		}
		if key == UFWKeyIncoming {
			return u.policy("INPUT")
		}
		return u.policy("FORWARD")
	}
	o, err := parseOpening(key)
	if err != nil {
		return "", err
	}
	var rules []UFWRule
	if installed {
		if rules, err = u.rules(ctx); err != nil {
			return "", err
		}
	}
	i := slices.IndexFunc(rules, func(r UFWRule) bool { return r.Same(o) })
	switch {
	case i < 0:
		return "", fmt.Errorf("%s: %w", key, platform.ErrStateNotSet)
	case rules[i].ByKit && rules[i].Action == UFWAllow:
		return RuleOfKit, nil
	default:
		return RuleOfOthers, nil
	}
}

func onOff(on bool) string {
	if on {
		return FirewallOn
	}
	return FirewallOff
}

// firewallCommands give key a value. They are nil for a value that the kit never
// writes.
func firewallCommands(key contract.StateKey, value string) [][]string {
	ctl := func(args ...string) []string { return append([]string{systemctlTool, flagNoAsking}, args...) }
	switch key {
	case UFWKeyOn:
		switch value {
		case FirewallOn:
			// --force only answers the question about open SSH connections.
			return [][]string{{ufwTool, "--force", cmdEnable}}
		case FirewallOff:
			return [][]string{{ufwTool, cmdDisable}}
		}
	case UFWKeyBoot:
		switch value {
		case FirewallOn:
			return [][]string{ctl("enable", ufwUnit)}
		case FirewallOff:
			return [][]string{ctl("disable", ufwUnit)}
		}
	case UFWKeyIncoming, UFWKeyRouted:
		if value == UFWAllow || value == UFWDeny || value == UFWReject {
			return [][]string{{ufwTool, "default", value, strings.TrimPrefix(string(key), "ufw.")}}
		}
	case AvahiKeyRunning:
		switch value {
		case AvahiRunning:
			return [][]string{ctl("start", avahiSocket, avahiService)}
		case AvahiWaiting:
			return [][]string{ctl("stop", avahiService), ctl("start", avahiSocket)}
		case AvahiStopped:
			// In one call, because the socket would start the service again.
			return [][]string{ctl("stop", avahiSocket, avahiService)}
		}
	case AvahiKeyBoot:
		switch value {
		case FirewallOn:
			return [][]string{ctl("enable", avahiService, avahiSocket)}
		case FirewallOff:
			return [][]string{ctl("disable", avahiService, avahiSocket)}
		}
	default:
		if o, err := parseOpening(key); err == nil && value == RuleOfKit {
			argv := append([]string{ufwTool, "prepend", UFWAllow}, o.words()...)
			return [][]string{append(argv, wordComment, ufwComment)}
		}
	}
	return nil
}

// Write changes key and looks again, because ufw can skip a change and still end
// without an error.
func (u UFW) Write(ctx context.Context, key contract.StateKey, want contract.State) error {
	commands := firewallCommands(key, want.Value)
	now, err := u.read(ctx, key)
	switch {
	case err != nil && !errors.Is(err, platform.ErrStateNotSet):
		return err
	case err == nil && now == want.Value:
		return nil
	case commands == nil:
		return fmt.Errorf("%w: %s cannot be %q", platform.ErrInvalidStateValue, key, want.Value)
	case now == RuleOfOthers:
		// UFW would put the new rule in its place.
		return fmt.Errorf("%w: %s", ErrRuleOfOthers, key)
	case now == ServiceMixed || now == ServiceBlocked:
		return fmt.Errorf("%w: %s is %s", platform.ErrInvalidStateValue, key, now)
	}
	return u.carryOut(ctx, key, want.Value, commands)
}

// Unset takes a rule of the kit away.
func (u UFW) Unset(ctx context.Context, key contract.StateKey) error {
	o, err := parseOpening(key)
	if err != nil {
		return fmt.Errorf("%w: %s always has a value", platform.ErrInvalidStateValue, key)
	}
	now, err := u.read(ctx, key)
	switch {
	case errors.Is(err, platform.ErrStateNotSet):
		return nil
	case err != nil:
		return err
	case now != RuleOfKit:
		return fmt.Errorf("%w: %s", ErrRuleOfOthers, key)
	}
	return u.carryOut(ctx, key, "", [][]string{append([]string{ufwTool, "delete", UFWAllow}, o.words()...)})
}

func (u UFW) carryOut(ctx context.Context, key contract.StateKey, want string, commands [][]string) error {
	for _, argv := range commands {
		if err := u.run(ctx, argv...); err != nil {
			return fmt.Errorf("write %s: %w", key, err)
		}
	}
	after, err := u.read(ctx, key)
	if err != nil && !errors.Is(err, platform.ErrStateNotSet) {
		return err
	}
	if after != want {
		return fmt.Errorf("%w: %s is %q, wanted %q", ErrFirewallNotChanged, key, after, want)
	}
	return nil
}

// Snapshot holds the fixed keys and the rules of the kit.
func (u UFW) Snapshot(ctx context.Context) (contract.Snapshot, error) {
	values := map[contract.StateKey]string{}
	for _, key := range u.Keys() {
		value, err := u.read(ctx, key)
		if err != nil {
			return contract.Snapshot{}, fmt.Errorf("snapshot of the firewall: %w", err)
		}
		values[key] = value
	}
	openings, err := u.openings(ctx)
	if err != nil {
		return contract.Snapshot{}, fmt.Errorf("snapshot of the firewall: %w", err)
	}
	for _, key := range openings {
		values[key] = RuleOfKit
	}
	data, err := json.Marshal(values)
	if err != nil {
		return contract.Snapshot{}, fmt.Errorf("snapshot of the firewall: %w", err)
	}
	return contract.Snapshot{Provider: u.Name(), Data: data}, nil
}

// openings are the keys of the rules that the kit wrote.
func (u UFW) openings(ctx context.Context) ([]contract.StateKey, error) {
	installed, err := u.there(ufwTool)
	if err != nil || !installed {
		return nil, err
	}
	rules, err := u.rules(ctx)
	if err != nil {
		return nil, err
	}
	var keys []contract.StateKey
	for _, r := range rules {
		if o, ok := r.Opening(); ok && r.ByKit {
			keys = append(keys, o.Key())
		}
	}
	return keys, nil
}

// Restore puts everything back as snap has it. The rules come first and turning on
// comes last, so no moment closes more than before.
func (u UFW) Restore(ctx context.Context, snap contract.Snapshot) error {
	if snap.Provider != u.Name() {
		return fmt.Errorf("%w: snapshot for %q", platform.ErrSnapshotProviderMismatch, snap.Provider)
	}
	var values map[contract.StateKey]string
	if err := json.Unmarshal(snap.Data, &values); err != nil {
		return fmt.Errorf("%w: %w", platform.ErrCorruptSnapshot, err)
	}
	fixed := []contract.StateKey{UFWKeyIncoming, UFWKeyRouted, UFWKeyBoot, UFWKeyOn, AvahiKeyRunning, AvahiKeyBoot}
	var rules []contract.StateKey
	for _, key := range slices.Sorted(maps.Keys(values)) {
		if IsUFWRuleKey(key) {
			rules = append(rules, key)
		}
	}
	var failed []error
	for _, key := range slices.Concat(rules, fixed) {
		if value, ok := values[key]; ok {
			failed = append(failed, u.Write(ctx, key, contract.State{Value: value}))
		}
	}
	now, err := u.openings(ctx)
	failed = append(failed, err)
	for _, key := range now {
		if _, before := values[key]; !before {
			failed = append(failed, u.Unset(ctx, key))
		}
	}
	return errors.Join(failed...)
}
