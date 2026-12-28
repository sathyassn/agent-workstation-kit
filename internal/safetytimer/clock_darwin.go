package safetytimer

import "golang.org/x/sys/unix"

// On macOS, CLOCK_MONOTONIC goes on while the machine sleeps (clock_gettime(3)).
const bootClock = unix.CLOCK_MONOTONIC
