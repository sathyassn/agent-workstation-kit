package runtimes

import (
	"context"
	"errors"
	"fmt"
)

// ErrStopped reports an apply that a person or the system stopped.
var ErrStopped = errors.New("stopped by request")

// Stopper ends the apply of a part that lets mise install, when the program is asked
// to stop. The part tools uses it too. The zero value never stops anything.
type Stopper struct {
	// Asked is Watch.Stopped.
	Asked func() (stop <-chan struct{}, release func())

	stop    <-chan struct{} // closes on a request to stop; nil while nobody listens
	release func()
}

// Apply runs do with a context that ends on a request to stop. It goes on to listen
// until Verify is over, because the engine puts the files back after an error.
func (s *Stopper) Apply(ctx context.Context, do func(context.Context) error) error {
	if s.Asked != nil && s.stop == nil {
		s.stop, s.release = s.Asked()
	}
	return s.run(ctx, do)
}

// Verify runs do like Apply. What follows it takes no time, so it ends the listening.
func (s *Stopper) Verify(ctx context.Context, do func(context.Context) error) error {
	defer func() {
		if s.release != nil {
			s.release()
		}
		s.stop, s.release = nil, nil
	}()
	return s.run(ctx, do)
}

// run adds ErrStopped to the error of a step that a request to stop ended.
func (s *Stopper) run(ctx context.Context, do func(context.Context) error) error {
	if s.stop == nil {
		return do(ctx)
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stop := s.stop
	select {
	case <-stop: // it came before, so no step starts
		cancel(ErrStopped)
	default:
	}
	go func() {
		select {
		case <-stop:
			cancel(ErrStopped)
		case <-ctx.Done():
		}
	}()
	if err := do(ctx); err != nil {
		if errors.Is(context.Cause(ctx), ErrStopped) {
			return fmt.Errorf("%w: %w", ErrStopped, err)
		}
		return err
	}
	return nil
}
