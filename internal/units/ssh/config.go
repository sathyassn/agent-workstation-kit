package ssh

import (
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/units/accounts"
)

// The options of the part.
const (
	// KeyAllowUsers names the accounts that may come in, with commas. Without it
	// they are the administrator and the people from [accounts].
	KeyAllowUsers contract.ConfigKey = "ssh.allow_users"
	// KeyPort and KeyListenAddress are where the SSH server of Ubuntu listens.
	KeyPort          contract.ConfigKey = "ssh.port"
	KeyListenAddress contract.ConfigKey = "ssh.listen_address"
	// KeyRemoteAccess follows from the plan of the machine: "on" or "off".
	KeyRemoteAccess contract.ConfigKey = "network.remote_access"
)

const (
	kwAlgorithms     = "pubkeyacceptedalgorithms"
	kwAllowUsers     = "allowusers"
	kwAllowGroups    = "allowgroups"
	kwAuthorizedKeys = "authorizedkeysfile"
	kwDenyGroups     = "denygroups"
	kwDenyUsers      = "denyusers"
	kwInclude        = "include"
	kwKbdInteractive = "kbdinteractiveauthentication"
	kwListenAddress  = "listenaddress"
	kwMatch          = "match"
	kwMethods        = "authenticationmethods"
	kwPort           = "port"

	defaultPort = 22
	matchAll    = "all"
	maxPort     = 65535
	rootAccount = "root"
	valAny      = "any"
	valNo       = "no"
	valNone     = "none"
	valYes      = "yes"
)

// ErrInvalidConfig reports an option that the part does not accept.
var ErrInvalidConfig = errors.New("invalid option")

// accountName is as in the part accounts, because an account that is there already can
// have such a name. It has no sign that means a pattern for sshd.
var accountName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,31}$`)

// config is the checked form of the options.
type config struct {
	users []string
	// agent is the account of the agents, which never comes in. It is empty on a
	// machine with one account for everything.
	agent        string
	port         int
	address      string
	remoteAccess bool
	// mac says that launchd listens for the server, so its settings do not.
	mac bool
}

// RemoteAccess is the option KeyRemoteAccess for a machine.
func RemoteAccess(on bool) map[contract.ConfigKey]string {
	return map[contract.ConfigKey]string{KeyRemoteAccess: managed.Access(on)}
}

// CheckOptions returns ErrInvalidConfig when an option is missing or not valid.
func CheckOptions(in contract.Inputs) error {
	goos := in.Platform.OS
	if goos == accounts.OSMacOS { // the plan of a machine calls it so
		goos = platform.Darwin
	}
	_, err := parseConfig(goos, in)
	return err
}

func parseConfig(goos string, inputs contract.Inputs) (config, error) {
	bad := func(key contract.ConfigKey, why string) error {
		return fmt.Errorf("%w: %s: %s", ErrInvalidConfig, key, why)
	}
	in := inputs.Config
	c := config{port: defaultPort, mac: goos == platform.Darwin}
	if inputs.Topology == contract.TopologySeparate {
		agent, err := accounts.ParseAgent(in)
		if err != nil {
			return config{}, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
		}
		c.agent = agent
	}
	names, given := in[KeyAllowUsers]
	if !given {
		names = in[accounts.ConfigKeyAdmin] + "," + in[accounts.ConfigKeyPeople]
	}
	for name := range strings.SplitSeq(names, ",") {
		name = strings.TrimSpace(name)
		switch {
		case name == "" || slices.Contains(c.users, name):
		case name == c.agent:
			return config{}, bad(KeyAllowUsers, name+" is the account of the agents, and that one never comes in over SSH")
		case name == rootAccount:
			return config{}, bad(KeyAllowUsers, "root cannot come in over SSH")
		case !accountName.MatchString(name):
			return config{}, bad(KeyAllowUsers, strconv.Quote(name)+" is not the name of an account")
		default:
			c.users = append(c.users, name)
		}
	}
	if len(c.users) == 0 {
		return config{}, bad(KeyAllowUsers, "name at least one account that may come in")
	}
	slices.Sort(c.users)
	if text := strings.TrimSpace(in[KeyPort]); text != "" {
		port, err := strconv.Atoi(text)
		if err != nil || port < 1 || port > maxPort {
			return config{}, bad(KeyPort, strconv.Quote(text)+" is not a port")
		}
		c.port = port
	}
	if text := strings.TrimSpace(in[KeyListenAddress]); text != "" {
		addr, err := netip.ParseAddr(text)
		if err != nil || addr.IsUnspecified() || addr.Zone() != "" {
			return config{}, bad(KeyListenAddress, "this is not one address of this machine")
		}
		c.address = addr.String()
	}
	// launchd opens the port on macOS, and sshd does not read these two there.
	if goos == platform.Darwin {
		if c.port != defaultPort {
			return config{}, bad(KeyPort, "macOS always uses port "+strconv.Itoa(defaultPort))
		}
		if c.address != "" {
			return config{}, bad(KeyListenAddress, "macOS always listens on all addresses. Use the firewall to keep others out")
		}
	}
	var err error
	if c.remoteAccess, err = managed.TakesAccess(in, KeyRemoteAccess); err != nil {
		return config{}, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	return c, nil
}

// directives are the lines of the file, in order.
func (c config) directives() []directive {
	one := func(keyword string, args ...string) directive { return directive{keyword: keyword, args: args} }
	lines := []directive{
		one(kwPort, strconv.Itoa(c.port)),
		one("permitrootlogin", valNo),
		one("passwordauthentication", valNo),
		one(kwKbdInteractive, valNo),
		one("pubkeyauthentication", valYes),
		// It also rules out the ways that have no line here, such as GSSAPI, Kerberos
		// and the sign-in of a whole host.
		one(kwMethods, "publickey"),
		one("permitemptypasswords", valNo),
		one("x11forwarding", valNo),
		one(kwAllowUsers, c.users...),
	}
	if c.agent != "" {
		// AllowUsers keeps the agents out already. This line still does when somebody
		// adds the account in a file of their own.
		lines = append(lines, one(kwDenyUsers, c.agent))
	}
	if c.address != "" {
		lines = append(lines, one(kwListenAddress, c.address))
	}
	return lines
}

// written are the names of the keywords as the manual writes them.
var written = map[string]string{
	kwPort: "Port", "permitrootlogin": "PermitRootLogin", "passwordauthentication": "PasswordAuthentication",
	kwKbdInteractive: "KbdInteractiveAuthentication", "pubkeyauthentication": "PubkeyAuthentication",
	"permitemptypasswords": "PermitEmptyPasswords", "x11forwarding": "X11Forwarding",
	kwAllowUsers: "AllowUsers", kwDenyUsers: "DenyUsers", kwListenAddress: "ListenAddress", kwMethods: "AuthenticationMethods",
}

func (c config) file() []byte {
	var b strings.Builder
	b.WriteString("# Written by the Agent Workstation Kit. To take it out, run: wskit ssh revert\n")
	for _, d := range c.directives() {
		b.WriteString(written[d.keyword] + " " + strings.Join(d.args, " ") + "\n")
	}
	return []byte(b.String())
}

// wrongIn compares c with what sshd says about one connection of the account name
// (sshd -T). It returns what is not as wanted, or empty text.
func (c config) wrongIn(answer, name string, groups groupsOf) string {
	got := map[string][]string{}
	for line := range strings.Lines(answer) {
		if keyword, value, ok := strings.Cut(strings.TrimSpace(line), " "); ok {
			got[strings.ToLower(keyword)] = append(got[strings.ToLower(keyword)], strings.Fields(value)...)
		}
	}
	if !c.mac {
		for _, port := range got[kwPort] {
			if port != strconv.Itoa(c.port) {
				return "it also listens on port " + port
			}
		}
		if slices.ContainsFunc(got[kwListenAddress], c.listensElsewhere) {
			return "it also listens on another address or port than " + string(KeyListenAddress) + " and " + string(KeyPort) + " say"
		}
	}
	if name != c.agent {
		for _, keyword := range []string{kwDenyUsers, kwDenyGroups, kwAllowGroups} {
			if values := got[keyword]; len(values) > 0 && keepsOut(keyword, values, name, groups) {
				return "it can keep " + name + " out: " + keyword + " " + directive{keyword: keyword, args: values}.shown()
			}
		}
		if slices.Contains(got["refuseconnection"], valYes) {
			return "it refuses every connection of " + name
		}
	}
	for _, d := range c.directives() {
		have := got[d.keyword]
		switch d.keyword {
		case kwPort:
			if !slices.Contains(have, d.args[0]) {
				return "it does not listen on port " + d.args[0]
			}
		case kwListenAddress:
			if len(have) == 0 {
				return "it does not listen on the address and port from " + string(KeyListenAddress) + " and " + string(KeyPort)
			}
		case kwDenyUsers:
			if !slices.Contains(have, c.agent) {
				return "it does not keep out " + c.agent + ", the account of the agents"
			}
		case kwAllowUsers:
			slices.Sort(have)
			have = slices.Compact(have) // a file of the person can name the same accounts
			if !slices.Equal(have, d.args) {
				return "it lets these accounts in: " + directive{keyword: d.keyword, args: have}.shown()
			}
		default:
			if !slices.Equal(have, d.args) {
				return d.keyword + " is " + strings.Join(have, " ")
			}
		}
	}
	return ""
}
