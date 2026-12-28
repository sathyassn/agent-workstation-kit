package cli

import (
	"context"
	"sync"

	"github.com/sathyassn/agent-workstation-kit/internal/units/runtimes"
)

// stopping is one request to stop, for one whole `runtimes apply --apply`. The unit
// listens only while it works. Before that, a signal would end the program at once,
// with the status of the signal. So the command listens from its start: until
// something is changed the request ends it, and from then on it is for the unit,
// which has to put the files back.
type stopping struct {
	mu       sync.Mutex
	stop     <-chan struct{}
	changing bool
}

// begin listens until end, and returns a context that a request ends as long as
// nothing is being changed.
func (s *stopping) begin(ctx context.Context, opts Options) (_ context.Context, end func()) {
	listen := stopSignals
	if opts.runtimesWatch != nil {
		listen = opts.runtimesWatch.Stopped
	}
	if listen == nil {
		return ctx, func() {}
	}
	stop, release := listen()
	ctx, cancel := context.WithCancelCause(ctx)
	s.mu.Lock()
	s.stop, s.changing = stop, false
	s.mu.Unlock()
	go func() {
		select {
		case <-stop:
			if s.early() {
				cancel(runtimes.ErrStopped)
			}
		case <-ctx.Done():
		}
	}()
	return ctx, func() {
		cancel(nil)
		release()
	}
}

// change says that the command changes something from now on. It fails when the
// request came before. The engine calls it under the lock, more than once.
func (s *stopping) change(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.changing && s.asked() {
		return runtimes.ErrStopped
	}
	s.changing = true
	return nil
}

// early reports a request that came before anything was changed.
func (s *stopping) early() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.changing && s.asked()
}

// asked is for callers that hold mu.
func (s *stopping) asked() bool {
	select {
	case <-s.stop: // blocks for ever without a channel
		return true
	default:
		return false
	}
}

// watch lets the unit hear the same request. The command gives the signals back.
func (s *stopping) watch(w runtimes.Watch) runtimes.Watch {
	if s == nil {
		return w
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if stop := s.stop; stop != nil {
		w.Stopped = func() (<-chan struct{}, func()) { return stop, func() {} }
	}
	return w
}
