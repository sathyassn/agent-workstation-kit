package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/health"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/units/baseline"
	"github.com/sathyassn/agent-workstation-kit/internal/units/catalog"
	"github.com/sathyassn/agent-workstation-kit/internal/units/power"
)

// Why a part is not there.
const (
	notOnThisSystem  = "this system has no such part"
	notInThisVersion = "not in this version"
)

// doctorPart has no connection on purpose: doctor changes nothing, so there is
// nothing to apply or to undo. Its commands are in doctor.go.
func doctorPart() machinePart {
	return machinePart{id: contract.UnitDoctor}
}

// askedPart is a part whose unit does not answer the health check by itself.
type askedPart struct {
	id     contract.UnitID
	status func(context.Context) (contract.Status, error)
	// verify can be nil. Then only the status counts.
	verify func(context.Context) (contract.Result, error)
}

func (p askedPart) ID() contract.UnitID { return p.id }

func (p askedPart) Status(ctx context.Context) (contract.Status, error) { return p.status(ctx) }

func (p askedPart) VerifyCurrent(ctx context.Context) (contract.Result, error) {
	if p.verify == nil {
		return contract.Result{Unit: p.id}, nil
	}
	return p.verify(ctx)
}

// platformMeta returns what the catalog says about a part on goos.
func platformMeta(entry catalog.Entry, goos string) catalog.PlatformMeta {
	if goos == platform.Darwin {
		return entry.MacOS
	}
	return entry.Linux
}

// healthParts are all parts of the catalog, as the health check asks them.
func healthParts(opts Options, goos string) []health.Part {
	var parts []health.Part
	for _, entry := range catalog.Entries() {
		id, meta := entry.ID, platformMeta(entry, goos)
		connected, isMachine := opts.MachineParts[id]
		isMachine = isMachine && meta.Scope == contract.ScopeRoot // workloads is a part of an account on a Mac
		switch {
		case id == contract.UnitDoctor: // it is the one that asks
		case !meta.Supported:
			parts = append(parts, health.Missing(id, notOnThisSystem))
		case isMachine:
			parts = append(parts, machineHealth(id, connected))
		case meta.Scope == contract.ScopeRoot:
			parts = append(parts, health.Missing(id, notInThisVersion))
		default:
			parts = append(parts, accountHealth(opts, id))
		}
	}
	return parts
}

// doctorParts are healthParts with what a part says only to doctor.
func doctorParts(opts Options, goos string) []health.Part {
	parts := healthParts(opts, goos)
	for i, p := range parts {
		connected, isMachine := opts.MachineParts[p.ID()]
		if connected.ForDoctor != nil {
			parts[i] = connected.ForDoctor(p)
		}
		if isMachine && opts.StaleWait != nil && machineScope(p.ID(), goos) {
			parts[i] = markedAnswer{Part: parts[i], wait: opts.StaleWait}
		}
	}
	return parts
}

// machineScope says whether goos has the part as one of an administrator.
func machineScope(id contract.UnitID, goos string) bool {
	return slices.ContainsFunc(catalog.Entries(), func(entry catalog.Entry) bool {
		meta := platformMeta(entry, goos)
		return entry.ID == id && meta.Supported && meta.Scope == contract.ScopeRoot
	})
}

// healthCommand is the command that a person types for a part.
func healthCommand(goos string, id contract.UnitID, v contract.Verb) string {
	for _, entry := range catalog.Entries() {
		if entry.ID == id && platformMeta(entry, goos).Scope == contract.ScopeRoot {
			return rootCommand(id, v)
		}
	}
	return programName + " " + id.String() + " " + v.String()
}

// machineHealth asks a connected administrator part.
func machineHealth(id contract.UnitID, part RootPart) health.Part {
	u, err := part.New()
	if err != nil {
		return askedPart{id: id, status: func(context.Context) (contract.Status, error) { return contract.Status{}, err }}
	}
	switch own := u.(type) {
	case *baseline.Unit:
		return baselineHealth(own)
	case *power.Unit:
		return powerHealth(own)
	case health.Part: // a managed unit and indexing
		return own
	}
	return askedPart{id: id, status: func(context.Context) (contract.Status, error) {
		return contract.Status{}, fmt.Errorf("%T does not answer the health check", u)
	}}
}

// baselineHealth asks the baseline. It calls a damaged record not applied and
// names the damage. For a person that is a change by somebody.
func baselineHealth(u *baseline.Unit) health.Part {
	return askedPart{
		id: u.ID(),
		status: func(ctx context.Context) (contract.Status, error) {
			st, err := unitStatus(ctx, u)
			st.Applied = st.Applied || len(st.Drift) > 0
			return st, err
		},
		verify: u.VerifyCurrent,
	}
}

// powerHealth asks power.The health check verifies only a part that is
// applied, so the Mac is one on which power acts.
func powerHealth(u *power.Unit) health.Part {
	needs := func(err error) error {
		if errors.Is(err, power.ErrNeedsAdministrator) {
			return fmt.Errorf("%w: %w", managed.ErrNeedsAdministrator, err)
		}
		return err
	}
	return askedPart{
		id: u.ID(),
		status: func(ctx context.Context) (contract.Status, error) {
			st, err := u.Status(ctx)
			return st, needs(err)
		},
		verify: func(ctx context.Context) (contract.Result, error) {
			res, _, err := u.VerifyCurrent(ctx, contract.Inputs{
				Platform: contract.PlatformFacts{OS: power.OSMacOS}, FormFactor: contract.FormFactorFixed,
				Config: map[contract.ConfigKey]string{power.KeyAlwaysOn: "true"},
			})
			return res, needs(err)
		},
	}
}

// accountHealth asks a part of the account that runs the command. An
// administrator gets no answer, because each account checks its own parts.
func accountHealth(opts Options, id contract.UnitID) health.Part {
	if part, ok := accountPartHealth(opts, id); ok {
		return part
	}
	return health.Missing(id, notInThisVersion)
}

func unitStatus(ctx context.Context, u contract.Unit) (contract.Status, error) {
	st, err := u.Status(ctx)
	if err != nil {
		return contract.Status{}, fmt.Errorf("status of %s: %w", u.ID(), err)
	}
	return st, nil
}
