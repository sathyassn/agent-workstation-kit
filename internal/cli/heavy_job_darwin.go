package cli

import (
	"context"
	"fmt"

	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits/heavyjob"
)

func heavyJobPlatform() (heavyjob.PressureSource, heavyjob.ProcessTable, uint64) {
	pressure := heavyjob.PressureFunc(func(ctx context.Context) (heavyjob.Level, error) {
		value, err := darwin.MemoryPressureLevel(ctx)
		if err != nil {
			return heavyjob.LevelUnknown, fmt.Errorf("read the memory pressure: %w", err)
		}
		level, err := heavyjob.LevelFromMacOS(value)
		if err != nil {
			return level, fmt.Errorf("read the memory pressure: %w", err)
		}
		return level, nil
	})
	memoryKiB, err := darwin.TotalMemoryKiB()
	if err != nil {
		memoryKiB = 0 // the limit then says that the size could not be read
	}
	return pressure, darwin.NewProcessInspector(), memoryKiB
}
