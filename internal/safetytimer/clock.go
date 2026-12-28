package safetytimer

import (
	"fmt"
	"time"

	"golang.org/x/sys/unix"
)

// SinceBoot is the time since the machine was started, with the time it slept.
// A changed date or time of day does not touch it. It starts again at zero after
// a restart, so it is only compared within one boot.
func SinceBoot() (time.Duration, error) {
	var ts unix.Timespec
	if err := unix.ClockGettime(bootClock, &ts); err != nil {
		return 0, fmt.Errorf("read the clock since the start of the machine: %w", err)
	}
	return time.Duration(ts.Nano()), nil
}
