package accounts

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Options of the part, in the table [accounts] of the file for --config. The first
// three come from the plan of the machine, which every part shares.
const (
	ConfigKeyAgent     contract.ConfigKey = "accounts.agent"
	ConfigKeyAdmin     contract.ConfigKey = "accounts.admin"
	ConfigKeyPeople    contract.ConfigKey = "accounts.people"
	ConfigKeyOperators contract.ConfigKey = "accounts.operators"
	ConfigKeyViewers   contract.ConfigKey = "accounts.viewers"
)

// Names of the systems as contract.PlatformFacts has them.
const (
	OSLinux = "linux"
	OSMacOS = "macos"
)

const (
	operatorsSuffix = "-operators"
	viewersSuffix   = "-viewers"

	rootName = "root"
	// The groups of the administrators on a Mac and on Ubuntu.
	macAdmins   = "admin"
	linuxAdmins = "sudo"
)

var (
	accountName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,31}$`)
	// agentName leaves room for the names of the two groups.
	agentName = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,21}$`)
)

// Keys are the options that only this part has.
func Keys() []contract.ConfigKey {
	return []contract.ConfigKey{ConfigKeyOperators, ConfigKeyViewers}
}

// OperatorsGroup is the group whose members work as agent.
func OperatorsGroup(agent string) string { return agent + operatorsSuffix }

// ViewersGroup is the group whose members only watch the sessions of agent.
func ViewersGroup(agent string) string { return agent + viewersSuffix }

// Config says who has an account.
type Config struct {
	// Agent is the account that the agents run in.
	Agent string
	// Admin is the administrator. This account is there already.
	Admin string
	// People are the named people without Admin.
	People []string
	// Operators may work as Agent, and Viewers only watch.
	Operators, Viewers []string
}

// CheckOptions reports an option that is missing or not valid.
func CheckOptions(in contract.Inputs) error {
	if in.Topology == contract.TopologySingle {
		return nil // the part does nothing
	}
	_, err := ParseConfig(in.Config)
	return err
}

func bad(key contract.ConfigKey, format string, values ...any) error {
	return &ValidationError{Field: key, Message: fmt.Sprintf(format, values...)}
}

// ParseAgent reads the name of the account that the agents run in.
func ParseAgent(cfg map[contract.ConfigKey]string) (string, error) {
	agent := strings.TrimSpace(cfg[ConfigKeyAgent])
	switch {
	case agent == "":
		return "", bad(ConfigKeyAgent, "name the account that the agents run in, such as agent-01")
	case !agentName.MatchString(agent) || agent == rootName:
		return "", bad(ConfigKeyAgent, "%q is not usable: 1 to 22 small letters, digits, _ and -, and not root", agent)
	}
	return agent, nil
}

// ParseConfig reads the names for a machine with separate accounts.
func ParseConfig(cfg map[contract.ConfigKey]string) (Config, error) {
	agent, err := ParseAgent(cfg)
	if err != nil {
		return Config{}, err
	}
	c := Config{Agent: agent, Admin: strings.TrimSpace(cfg[ConfigKeyAdmin])}
	switch {
	case c.Admin == "":
		return Config{}, bad(ConfigKeyAdmin, "name the account of the administrator, which must be there already")
	case !accountName.MatchString(c.Admin):
		return Config{}, bad(ConfigKeyAdmin, "%q is not the name of one account", c.Admin)
	}
	lists := map[contract.ConfigKey][]string{}
	for _, key := range []contract.ConfigKey{ConfigKeyAdmin, ConfigKeyPeople, ConfigKeyOperators, ConfigKeyViewers} {
		for name := range strings.SplitSeq(cfg[key], ",") {
			name = strings.TrimSpace(name)
			switch {
			case name == "" || slices.Contains(lists[key], name):
				continue
			case !accountName.MatchString(name) || name == rootName:
				return Config{}, bad(key, "%q is not a usable name of an account", name)
			case name == c.Agent:
				return Config{}, bad(key, "%s is the account of the agents, and that is an account of its own", name)
			}
			lists[key] = append(lists[key], name)
		}
	}
	c.People = slices.DeleteFunc(slices.Clone(lists[ConfigKeyPeople]), func(name string) bool { return name == c.Admin })
	c.Viewers = lists[ConfigKeyViewers]
	c.Operators = lists[ConfigKeyOperators]
	if _, given := cfg[ConfigKeyOperators]; !given {
		// The people of the machine work with its agents.
		c.Operators = slices.DeleteFunc(slices.Clone(lists[ConfigKeyPeople]), func(name string) bool { return slices.Contains(c.Viewers, name) })
	}
	for _, name := range c.Viewers {
		if slices.Contains(c.Operators, name) {
			return Config{}, bad(ConfigKeyViewers, "%s is in %s too; choose one", name, ConfigKeyOperators)
		}
	}
	return c, nil
}
