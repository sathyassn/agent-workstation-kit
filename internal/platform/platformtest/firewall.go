package platformtest

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	fakeUFW         = "/usr/sbin/ufw"
	fakeUFWConfig   = "/etc/ufw/ufw.conf"
	fakeUFWDefaults = "/etc/default/ufw"
	fakeUFWRules    = "/etc/ufw/user.rules"
	fakeSystemctl   = "/usr/bin/systemctl"

	avahiServiceUnit = "avahi-daemon.service"
	avahiSocketUnit  = "avahi-daemon.socket"

	fakeOn       = "on"
	fakeEnabled  = "enabled"
	fakeDisabled = "disabled"
	fakeComment  = " comment "
	fakeProgram  = "a program\n"
	fakeYes      = "yes"
	fakeShow     = "show"
	fakeEnable   = "enable"
	fakeDisable  = "disable"
	fakeInactive = "inactive"

	// Chains and targets of iptables, and words of a UFW rule.
	chainInput    = "INPUT"
	chainForward  = "FORWARD"
	targetAccept  = "ACCEPT"
	dirForward    = "FWD"
	wordIn        = "in"
	wordOut       = "out"
	wordAny       = "any"
	optionBlocked = "--getblockall"
)

// UFW is a made-up Ubuntu with the firewall UFW and a few units of systemd. It answers
// ufw and systemctl as version 0.36.2 of UFW does. The settings and the rules are in
// files below Root, so a comparison of the files sees them.
type UFW struct {
	Root string

	mu sync.Mutex
	// loaded says that the rules work now.
	loaded bool
	v4, v6 []string
	units  map[string]*FakeUnit
	calls  []string
	ignore string
	// packages is what dpkg-query lists.
	packages string
	// loadedInput and loadedForward are the policies that iptables has now for
	// INPUT and FORWARD; "" is that of the file. tablesFail makes iptables fail.
	loadedInput, loadedForward string
	tablesFail                 bool
}

// SetLoadedInput makes the system use policy for INPUT, such as "ACCEPT", whatever
// the file of UFW says, as after a change of the file without a reload. fail makes
// iptables give no answer.
func (m *UFW) SetLoadedInput(policy string, fail bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.loadedInput, m.tablesFail = policy, fail
}

// SetLoadedForward is SetLoadedInput for FORWARD.
func (m *UFW) SetLoadedForward(policy string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.loadedForward = policy
}

// tables answers `iptables -S INPUT` and `iptables -S FORWARD`.
func (m *UFW) tables(chain string) (platform.ExecResult, error) {
	if m.tablesFail {
		return platform.ExecResult{ExitCode: 1, Stderr: "iptables: no answer"}, nil
	}
	policy := map[string]string{chainInput: m.loadedInput, chainForward: m.loadedForward}[chain]
	if policy == "" {
		text, err := m.text(fakeUFWDefaults)
		if err != nil {
			return platform.ExecResult{}, err
		}
		for line := range strings.Lines(text) {
			if value, ok := strings.CutPrefix(strings.TrimSpace(line), "DEFAULT_"+chain+"_POLICY="); ok {
				policy = strings.Trim(value, `"`)
			}
		}
	}
	if !m.loaded {
		policy = targetAccept
	}
	return platform.ExecResult{Stdout: "-P " + chain + " " + policy + "\n-N ufw-before-input\n"}, nil
}

// FakeUnit is one unit of systemd. File is as systemctl prints it, such as "enabled".
type FakeUnit struct {
	File   string
	Active bool
	// Started is when the unit started; zero is just now. StartUnknown makes systemd
	// say no time.
	Started      time.Time
	StartUnknown bool
}

var _ platform.CommandRunner = (*UFW)(nil)

// NewUFW makes a machine where UFW is installed, on or off, with rules such as
// "allow 22/tcp". SSH waits at its socket, and Avahi runs.
func NewUFW(root string, on bool, rules ...string) (*UFW, error) {
	m := &UFW{Root: root, loaded: on, v4: slices.Clone(rules), v6: slices.Clone(rules), units: map[string]*FakeUnit{
		"ufw.service": {File: fakeEnabled, Active: true}, "ssh.socket": {File: fakeEnabled, Active: true},
		"ssh.service": {File: fakeDisabled}, avahiServiceUnit: {File: fakeEnabled, Active: true}, avahiSocketUnit: {File: fakeEnabled, Active: true},
	}}
	for path, text := range map[string]string{
		fakeUFW: fakeProgram, "/usr/sbin/avahi-daemon": fakeProgram, "/proc/sys/net/ipv6/conf": "",
		fakeUFWConfig:   "# /etc/ufw/ufw.conf\nENABLED=" + map[bool]string{true: fakeYes, false: "no"}[on] + "\nLOGLEVEL=low\n",
		fakeUFWDefaults: "IPV6=yes\nDEFAULT_INPUT_POLICY=\"DROP\"\nDEFAULT_OUTPUT_POLICY=\"ACCEPT\"\nDEFAULT_FORWARD_POLICY=\"DROP\"\n",
	} {
		if err := m.write(path, text); err != nil {
			return nil, err
		}
	}
	return m, m.save()
}

// Host reads this machine.
func (m *UFW) Host() platform.HostReader {
	return platform.HostReader{Root: m.Root, Runner: m, CheckTool: func(string) error { return nil }}
}

// AddCards gives the machine network cards.
func (m *UFW) AddCards(names ...string) error {
	for _, name := range names {
		if err := m.write("/sys/class/net/"+name+"/device/vendor", "0x1af4\n"); err != nil {
			return err
		}
	}
	return nil
}

// SetUnit changes how a unit is.
func (m *UFW) SetUnit(name string, unit FakeUnit) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.units[name] = &unit
}

// SetLoaded changes only whether the rules work now, as a cut in the middle of a
// command of UFW does.
func (m *UFW) SetLoaded(loaded bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.loaded = loaded
}

// DropIPv6 takes the rules for IPv6 away, as a cut between the two families does.
func (m *UFW) DropIPv6() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.v6 = nil
}

// SetFamilyRules sets the IPv4 and IPv6 rule tables independently, to model
// divergent family rules in `ufw status`.
func (m *UFW) SetFamilyRules(v4, v6 []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.v4 = slices.Clone(v4)
	m.v6 = slices.Clone(v6)
	_ = m.save()
}

// Ignore makes each command that begins with line end well and change nothing. "" is
// none.
func (m *UFW) Ignore(line string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ignore = line
}

// Changes are the commands so far that change something.
func (m *UFW) Changes() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.calls)
}

// State is what the files do not show.
func (m *UFW) State() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	lines := []string{fmt.Sprintf("loaded %t", m.loaded)}
	for name, unit := range m.units {
		lines = append(lines, fmt.Sprintf("%s %+v", name, *unit))
	}
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}

func (m *UFW) write(path, text string) error {
	name := filepath.Join(m.Root, path)
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		return fmt.Errorf("made-up firewall: %w", err)
	}
	if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
		return fmt.Errorf("made-up firewall: %w", err)
	}
	return nil
}

func (m *UFW) save() error {
	return m.write(fakeUFWRules, "v4\n"+strings.Join(m.v4, "\n")+"\nv6\n"+strings.Join(m.v6, "\n")+"\n")
}

func (m *UFW) text(path string) (string, error) {
	data, err := os.ReadFile(filepath.Join(m.Root, path)) //nolint:gosec // below the test's own folder
	if err != nil {
		return "", fmt.Errorf("made-up firewall: %w", err)
	}
	return string(data), nil
}

// assign changes one NAME=value line of a file.
func (m *UFW) assign(path, name, value string) error {
	text, err := m.text(path)
	if err != nil {
		return err
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, name+"=") {
			lines[i] = name + "=" + value
		}
	}
	return m.write(path, strings.Join(lines, "\n"))
}

func (m *UFW) enabled() (bool, error) {
	text, err := m.text(fakeUFWConfig)
	return strings.Contains(text, "\nENABLED=yes\n"), err
}

// Run answers one command.
func (m *UFW) Run(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	args := slices.DeleteFunc(slices.Clone(spec.Argv[1:]), func(a string) bool {
		return a == "--force" || a == "--no-ask-password" || a == "--no-pager"
	})
	line := strings.Join(args, " ")
	if m.ignore != "" && strings.HasPrefix(line, m.ignore) {
		return platform.ExecResult{}, nil
	}
	var out string
	var err error
	switch spec.Argv[0] {
	case fakeUFW:
		out, err = m.ufw(args, line)
	case fakeSystemctl:
		out, err = m.systemctl(args)
	case "/usr/sbin/iptables", "/usr/sbin/ip6tables":
		if chain, ok := strings.CutPrefix(line, "-S "); ok && (chain == chainInput || chain == chainForward) {
			return m.tables(chain)
		}
	case "/bin/sh": // the reload of the kit
		switch reload := strings.Join(spec.Argv, " "); {
		case strings.Contains(reload, "ufw-init"):
			m.loaded, err = m.enabled()
		case strings.HasSuffix(reload, noMachineUnit) && m.units[noMachineUnit] != nil && m.units[noMachineUnit].Active:
			m.calls = append(m.calls, "restart "+noMachineUnit)
			m.units[noMachineUnit].Started = time.Time{} // now
		}
	case "/usr/bin/dpkg-query":
		if m.packages == "" {
			return platform.ExecResult{ExitCode: 1, Stderr: "dpkg-query: no packages found"}, nil
		}
		out = m.packages
	}
	return platform.ExecResult{Stdout: out}, err
}

func (m *UFW) ufw(args []string, line string) (string, error) {
	switch line {
	case "status":
		return m.status(), nil
	case "show added":
		return m.added(), nil
	}
	m.calls = append(m.calls, "ufw "+line)
	switch args[0] {
	case fakeEnable, fakeDisable:
		m.loaded = args[0] == fakeEnable
		return "", m.assign(fakeUFWConfig, "ENABLED", map[bool]string{true: fakeYes, false: "no"}[m.loaded])
	case "default":
		chain := map[string]string{"incoming": chainInput, "outgoing": "OUTPUT", "routed": chainForward}[args[2]]
		policy := map[string]string{"allow": targetAccept, "deny": "DROP", "reject": "REJECT"}[args[1]]
		return "", m.assign(fakeUFWDefaults, "DEFAULT_"+chain+"_POLICY", `"`+policy+`"`)
	case "prepend":
		rule, comment, _ := strings.Cut(strings.TrimPrefix(line, "prepend "), fakeComment)
		if comment != "" {
			rule += fakeComment + "'" + comment + "'"
		}
		for _, rules := range []*[]string{&m.v4, &m.v6} {
			if !slices.ContainsFunc(*rules, func(r string) bool { return sameRule(r, rule) }) {
				*rules = slices.Insert(*rules, 0, rule)
			}
		}
		return "Rule inserted\n", m.save()
	case "delete":
		rule := strings.TrimPrefix(line, "delete ")
		for _, rules := range []*[]string{&m.v4, &m.v6} {
			*rules = slices.DeleteFunc(*rules, func(r string) bool { text, _, _ := strings.Cut(r, fakeComment); return text == rule })
		}
		return "Rule deleted\n", m.save()
	}
	return "", fmt.Errorf("made-up firewall: ufw %s", line)
}

// sameRule compares two rules without the action and the comment. UFW keeps only one of
// them.
func sameRule(a, b string) bool {
	about := func(rule string) string {
		rule, _, _ = strings.Cut(rule, fakeComment)
		_, rest, _ := strings.Cut(rule, " ")
		return rest
	}
	return about(a) == about(b)
}

func (m *UFW) added() string {
	out := "Added user rules (see 'ufw status' for running firewall):\n"
	if len(m.v4)+len(m.v6) == 0 {
		return out + "(None)\n"
	}
	var shown []string
	for _, rule := range slices.Concat(m.v4, m.v6) {
		if !slices.Contains(shown, rule) {
			shown = append(shown, rule)
			out += "ufw " + rule + "\n"
		}
	}
	return out
}

// status formats m.v4 and m.v6 as `ufw status` does in UFW 0.36.2.
func (m *UFW) status() string {
	if !m.loaded {
		return "Status: inactive\n"
	}
	out := "Status: active\n\nTo                         Action      From\n--                         ------      ----\n"
	for _, group := range []struct {
		v6    bool
		rules []string
	}{{false, m.v4}, {true, m.v6}} {
		for _, rule := range group.rules {
			if row, ok := formatUFWStatusRow(rule, group.v6); ok {
				out += row + "\n"
			}
		}
	}
	return out
}

func formatUFWStatusRow(rule string, v6 bool) (string, bool) {
	rule, _, _ = strings.Cut(rule, fakeComment)
	words := strings.Fields(rule)
	if len(words) < 2 {
		return "", false
	}
	dir := "IN"
	if words[0] == "route" {
		dir = dirForward
		words = words[1:]
	}
	if len(words) < 2 {
		return "", false
	}
	action := strings.ToUpper(words[0])
	var ifaceIn, fromAddr, toAddr, toPort, proto, toApp string
	port := &toPort
	app := &toApp
	for i := 1; i < len(words); i++ {
		w := words[i]
		switch w {
		case "log", "log-all":
			continue
		case wordIn, wordOut:
			if w == wordOut && dir != dirForward {
				dir = "OUT"
			}
			if i+2 < len(words) && words[i+1] == "on" {
				if w == wordIn {
					ifaceIn = words[i+2]
				}
				i += 2
			}
		case "from":
			if i+1 < len(words) {
				i++
				if words[i] != wordAny {
					fromAddr = words[i]
				}
				port, app = new(string), new(string)
			}
		case "to":
			if i+1 < len(words) {
				i++
				if words[i] != wordAny {
					toAddr = words[i]
				}
				port, app = &toPort, &toApp
			}
		case "port":
			if i+1 < len(words) {
				i++
				*port = words[i]
			}
		case "proto":
			if i+1 < len(words) {
				i++
				proto = words[i]
			}
		case "app":
			if i+1 < len(words) {
				i++
				*app = strings.Trim(words[i], "'")
			}
		default:
			if len(w) > 0 && w[0] >= '0' && w[0] <= '9' {
				toPort, proto, _ = strings.Cut(w, "/")
			} else {
				toApp = strings.Trim(w, "'")
			}
		}
	}
	isV4Addr := func(a string) bool { return strings.Contains(a, ".") }
	isV6Addr := func(a string) bool { return strings.Contains(a, ":") }
	if v6 && (isV4Addr(fromAddr) || isV4Addr(toAddr)) {
		return "", false
	}
	if !v6 && (isV6Addr(fromAddr) || isV6Addr(toAddr)) {
		return "", false
	}
	suffix := ""
	if v6 {
		suffix = " (v6)"
	}
	toCol := "Anywhere"
	switch {
	case toPort != "":
		toCol = toPort
		if proto != "" {
			toCol += "/" + proto
		}
		if toAddr != "" {
			toCol = toAddr + " " + toCol
		}
	case toApp != "":
		toCol = toApp
		if toAddr != "" {
			toCol = toAddr + " " + toCol
		}
	case toAddr != "":
		toCol = toAddr
	}
	if toAddr == "" {
		toCol += suffix
	}
	if ifaceIn != "" {
		toCol += " on " + ifaceIn
	}
	fromCol := "Anywhere" + suffix
	if fromAddr != "" {
		fromCol = fromAddr
	}
	return toCol + "  " + action + " " + dir + "  " + fromCol, true
}

func (m *UFW) systemctl(args []string) (string, error) {
	if args[0] == fakeShow && slices.Contains(args, "--property=ActiveEnterTimestamp") {
		unit := m.units[args[len(args)-1]]
		if unit == nil || !unit.Active || unit.StartUnknown {
			return "ActiveEnterTimestamp=\n", nil
		}
		started := unit.Started
		if started.IsZero() {
			started = time.Now().Add(2 * time.Second) // after every file of the test, in another second
		}
		return fmt.Sprintf("ActiveEnterTimestamp=@%d\n", started.Unix()), nil
	}
	if args[0] == fakeShow {
		unit := m.units[args[len(args)-1]]
		if unit == nil {
			return "LoadState=not-found\nUnitFileState=\nActiveState=inactive\n", nil
		}
		load := "LoadState=loaded"
		if unit.File == "masked" {
			load = "LoadState=masked"
		}
		return load + "\nUnitFileState=" + unit.File + "\nActiveState=" + map[bool]string{true: "active", false: fakeInactive}[unit.Active] + "\n", nil
	}
	m.calls = append(m.calls, "systemctl "+strings.Join(args, " "))
	for _, name := range args[1:] {
		unit := m.units[name]
		if unit == nil {
			return "", fmt.Errorf("made-up firewall: no unit %s", name)
		}
		// The service of Avahi needs its socket, and both are enabled together.
		together := []*FakeUnit{unit}
		if name == avahiServiceUnit {
			together = append(together, m.units[avahiSocketUnit])
		}
		switch args[0] {
		case "start":
			for _, u := range together {
				u.Active = true
			}
		case "stop":
			unit.Active = false
			if name == avahiSocketUnit {
				m.units[avahiServiceUnit].Active = false
			}
		case fakeEnable, fakeDisable:
			for _, u := range together {
				u.File = args[0] + "d"
			}
		default:
			return "", fmt.Errorf("made-up firewall: systemctl %s", args[0])
		}
	}
	return "", nil
}

// AppFirewall is a made-up Mac with the application firewall. It answers with the words
// of macOS 27.
type AppFirewall struct {
	// Refuse makes every change end without an error and without an effect, as on a
	// Mac that an organisation manages.
	Refuse bool
	// SSHBlocked is a rule against the SSH server.
	SSHBlocked bool
	// ScreenSharing is what the firewall says about Screen Sharing, such as "blocked.".
	// "" is "permitted.".
	ScreenSharing string
	// SeparateBlockAll answers as an earlier macOS: --getglobalstate leaves Block All
	// out, and only --getblockall says it.
	SeparateBlockAll bool
	// BlockAllFails makes --getblockall fail.
	BlockAllFails bool

	mu      sync.Mutex
	set     map[string]bool
	sshOn   bool
	changes []string
}

// NewAppFirewall makes a Mac with the firewall off, as it comes. sshOn is Remote Login.
func NewAppFirewall(sshOn bool) *AppFirewall {
	return &AppFirewall{sshOn: sshOn, set: map[string]bool{"allowsigned": true}}
}

// Set changes a switch, such as "globalstate", "stealthmode", "blockall" or
// "allowsigned".
func (m *AppFirewall) Set(name string, on bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.set[name] = on
}

// Changes are the commands so far that change something.
func (m *AppFirewall) Changes() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.changes)
}

// Host reads this Mac, with its files below root.
func (m *AppFirewall) Host(root string) platform.HostReader {
	return platform.HostReader{Root: root, Runner: m, CheckTool: func(string) error { return nil }}
}

// Run answers one command.
func (m *AppFirewall) Run(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if strings.HasSuffix(spec.Argv[0], "launchctl") {
		return platform.ExecResult{ExitCode: map[bool]int{true: 0, false: 113}[m.sshOn]}, nil
	}
	if len(spec.Argv) < 2 {
		return platform.ExecResult{ExitCode: 1}, nil
	}
	option := spec.Argv[1]
	if name, ok := strings.CutPrefix(option, "--set"); ok && len(spec.Argv) == 3 {
		m.changes = append(m.changes, option+" "+spec.Argv[2])
		if !m.Refuse {
			m.set[name] = spec.Argv[2] == fakeOn
		}
		return platform.ExecResult{}, nil
	}
	word := func(name, on, off string) string { return map[bool]string{true: on, false: off}[m.set[name]] }
	// As macOS 26.5.2 does, blocking everything answers for the whole firewall.
	state := word("globalstate", "enabled. (State = 1)", "disabled. (State = 0)")
	if m.set["blockall"] && !m.SeparateBlockAll {
		state = "blocking all non-essential incoming connections. (State = 2)"
	}
	if option == optionBlocked && m.BlockAllFails {
		return platform.ExecResult{ExitCode: 1, Stderr: "no answer"}, nil
	}
	answers := map[string]string{
		"--getglobalstate": "Firewall is " + state,
		"--getstealthmode": "Firewall stealth mode is " + word("stealthmode", fakeOn, "off"),
		optionBlocked:      "Firewall has block all state set to " + word("blockall", fakeEnabled+".", fakeDisabled+"."),
		"--getallowsigned": "Automatically allow built-in signed software " + word("allowsigned", "ENABLED.", "DISABLED.") +
			"\nAutomatically allow downloaded signed software ENABLED.",
	}
	if option == "--getappblocked" && len(spec.Argv) == 3 {
		rule := "permitted."
		switch program := spec.Argv[2]; {
		case strings.HasSuffix(program, "sshd-keygen-wrapper") && m.SSHBlocked:
			rule = "blocked."
		case strings.HasSuffix(program, "screensharingd") && m.ScreenSharing != "":
			rule = m.ScreenSharing
		}
		answers[option] = "Incoming connection to " + spec.Argv[2] + " is " + rule
	}
	answer, ok := answers[option]
	if !ok {
		return platform.ExecResult{ExitCode: 1, Stderr: "unknown option"}, nil
	}
	return platform.ExecResult{Stdout: answer + "\n"}, nil
}
