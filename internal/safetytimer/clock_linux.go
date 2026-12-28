package safetytimer

import "golang.org/x/sys/unix"

// On Linux, CLOCK_MONOTONIC stops while the machine sleeps, and CLOCK_BOOTTIME
// goes on (clock_gettime(2)).
const bootClock = unix.CLOCK_BOOTTIME
