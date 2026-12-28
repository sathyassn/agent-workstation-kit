package agentctl

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/units/accounts"
)

// ConfigKeyTarget is the name of this machine in the commands of agentctl, such as
// acme-ws-001. Without it, that is the host name.
const ConfigKeyTarget contract.ConfigKey = "agentctl.target"

// ErrInvalidConfig reports an option that is not valid.
var ErrInvalidConfig = errors.New("an option of agentctl is not valid")

// targetName is also what agentctl accepts. It is safe in the file that the programs
// read.
var targetName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

// Keys are the options that only this part has.
func Keys() []contract.ConfigKey { return []contract.ConfigKey{ConfigKeyTarget} }

// CheckOptions reports an option that is missing or not valid.
func CheckOptions(in contract.Inputs) error {
	if in.Topology == contract.TopologySingle {
		return nil // the part does nothing
	}
	_, _, err := parseConfig(in.Config)
	return err
}

// parseConfig returns the account of the agents and the target, which can be empty.
func parseConfig(cfg map[contract.ConfigKey]string) (agent, target string, err error) {
	if agent, err = accounts.ParseAgent(cfg); err != nil {
		return "", "", err //nolint:wrapcheck // it names the option
	}
	target = strings.TrimSpace(cfg[ConfigKeyTarget])
	if target != "" && !targetName.MatchString(target) {
		return "", "", fmt.Errorf("%w: %s: %q has something else than letters, digits, dots, _ and -", ErrInvalidConfig, ConfigKeyTarget, target)
	}
	return agent, target, nil
}
