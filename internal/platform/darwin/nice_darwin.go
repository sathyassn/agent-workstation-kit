//go:build darwin

package darwin

import "golang.org/x/sys/unix"

func processNice(pid int) (int, bool) {
	prio, err := unix.Getpriority(unix.PRIO_PROCESS, pid)
	if err != nil {
		return 0, false
	}
	return prio, true
}
