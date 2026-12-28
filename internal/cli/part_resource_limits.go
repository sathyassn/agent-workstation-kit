package cli

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits"
)

func resourceLimitsPart() machinePart {
	p := limitsPart(newResourceLimits)
	return machinePart{id: p.id, keys: p.keys, root: withAgentAccount(p.connect(), os.Getenv)}
}

func limitsPart(unit func() (*managed.Unit, error)) managedPart {
	return managedPart{
		id: contract.UnitResourceLimits, new: unit, keys: resourcelimits.Keys(),
		check: func(in contract.Inputs) error {
			// The account of the agents comes after this check.
			if _, err := resourcelimits.ParseConfig(in.Config, apDefaultAccount); err != nil {
				return fmt.Errorf("the options under [resources]: %w", err)
			}
			return nil
		},
	}
}

func newResourceLimits() (*managed.Unit, error) {
	host, hostErr := linux.NewResourceAdapter("", nil, linux.DefaultResourceBinaries())
	sysctl, sysctlErr := linux.NewSysctlProvider("")
	masks, masksErr := linux.NewUnitMaskProvider("")
	if err := errors.Join(hostErr, sysctlErr, masksErr); err != nil {
		return nil, fmt.Errorf("read the machine: %w", err)
	}
	u, err := resourcelimits.New(resourcelimits.Options{
		Host: host, OOMD: linux.NewOomdServiceProvider(nil, ""), Sysctl: sysctl, UnitMasks: masks,
	})
	if err != nil {
		return nil, fmt.Errorf("set up the part: %w", err)
	}
	return u, nil
}

// withAgentAccount adds the account of the agents to the inputs of part, unless
// the last apply already named it. Only Ubuntu has the limits, so elsewhere the part
// needs no account, and its plan says that it has nothing to do.
func withAgentAccount(part RootPart, getenv func(string) string) RootPart {
	inputs := part.Inputs
	part.Inputs = func(ctx context.Context, config string) (contract.Inputs, error) {
		in, err := inputs(ctx, config)
		if err != nil || in.Config[resourcelimits.KeyAgentAccount] != "" || in.Platform.OS != platform.Linux {
			return in, err
		}
		account, err := agentAccount(config, in.Topology, getenv)
		if err != nil {
			return contract.Inputs{}, err
		}
		in.Config[resourcelimits.KeyAgentAccount] = account
		return in, nil
	}
	return part
}

// agentAccount is the account that runs the agents. With one account for
// everything and no name in the file, it is the one that called sudo, or without
// sudo the one that asks, as in setup of an account.
func agentAccount(config string, topology contract.Topology, getenv func(string) string) (string, error) {
	cfg, err := readPlanningConfig(config)
	if err != nil {
		return "", err
	}
	names := cfg.Accounts
	switch {
	case names.Agent != "":
		return names.Agent, nil
	case topology == contract.TopologySeparate:
		return apDefaultAccount, nil
	case names.Setup != "":
		return names.Setup, nil
	}
	caller := getenv("SUDO_USER")
	if caller == "" { // nobody called sudo
		caller = getenv("USER")
	}
	if caller != "" && caller != "root" {
		return caller, nil
	}
	return "", NewError(ClassUsage, fmt.Errorf("%w: name the account that runs the agents in the file for --%s: setup under [accounts]", ErrUsage, flagConfig))
}
