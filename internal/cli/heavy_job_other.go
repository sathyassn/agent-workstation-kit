//go:build !darwin

package cli

import "github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits/heavyjob"

// heavyJobPlatform has nothing to read here: only macOS counts heavy jobs.
func heavyJobPlatform() (heavyjob.PressureSource, heavyjob.ProcessTable, uint64) {
	return nil, nil, 0
}
