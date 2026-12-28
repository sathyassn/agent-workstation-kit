package cli

import (
	"os"
	"os/signal"
	"sync"
	"syscall"
)

// stopSignals returns a channel that closes when the program is asked to stop: Ctrl-C,
// a closed terminal, or the stop signal of a shutdown. A signal that the program was
// started to ignore, as with nohup, stays ignored.
//
// release gives the signals back. After one has arrived, it does nothing: the program
// is about to end by itself then, and a second signal must not cut that off.
func stopSignals() (stop <-chan struct{}, release func()) {
	var wanted []os.Signal
	for _, s := range []os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP} {
		if !signal.Ignored(s) {
			wanted = append(wanted, s)
		}
	}
	asked, released := make(chan struct{}), make(chan struct{})
	if len(wanted) == 0 { // Notify without a signal would mean all of them
		return asked, func() {}
	}
	arrived := make(chan os.Signal, 1)
	signal.Notify(arrived, wanted...)
	go func() {
		select {
		case <-arrived:
			close(asked)
		case <-released:
			signal.Stop(arrived)
		}
	}()
	return asked, sync.OnceFunc(func() { close(released) })
}
