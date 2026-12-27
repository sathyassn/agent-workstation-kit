package cli

import (
	"fmt"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/units/snapshots"
)

func snapshotsPart() machinePart {
	p := snapshotPart(func() (*managed.Unit, error) { return snapshots.New(snapshots.Options{}) })
	return machinePart{id: p.id, keys: p.keys, root: p.connect()}
}

func snapshotPart(unit func() (*managed.Unit, error)) managedPart {
	return managedPart{
		id: contract.UnitSnapshots, new: unit, keys: snapshots.Keys(),
		check: func(in contract.Inputs) error {
			if _, err := snapshots.ParseConfig(in.Config); err != nil {
				return fmt.Errorf("the options under [snapshots]: %w", err)
			}
			return nil
		},
	}
}
