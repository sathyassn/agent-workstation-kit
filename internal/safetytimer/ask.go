package safetytimer

import (
	"context"
	"fmt"
	"syscall"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// within runs call and gives up after limit, also when call does not listen to
// its context. A call that listens gets a moment more, so that it can say why it
// ended. A call that is given up can go on in the background until this program
// ends, so it must not be able to do harm there.
func within[T any](ctx context.Context, limit time.Duration, what string, call func(context.Context) (T, error)) (T, error) {
	type answer struct {
		value T
		err   error
	}
	limited, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	got := make(chan answer, 1)
	go func() {
		v, err := call(limited)
		got <- answer{v, err}
	}()
	select {
	case a := <-got:
		return a.value, a.err
	case <-limited.Done():
	}
	last := time.NewTimer(lastWords)
	defer last.Stop()
	select {
	case a := <-got:
		return a.value, a.err
	case <-last.C:
		var none T
		return none, fmt.Errorf("%w: %s: %w", ErrNoReply, what, limited.Err())
	}
}

func (t *Timer) self(ctx context.Context) (platform.ProcessIdentity, error) {
	return within(ctx, t.o.ReplyTime, "the identity of this program", t.o.Processes.Self)
}

func (t *Timer) alive(ctx context.Context, id platform.ProcessIdentity) (bool, error) {
	return within(ctx, t.o.ReplyTime, "whether a process lives", func(ctx context.Context) (bool, error) {
		return t.o.Processes.Alive(ctx, id)
	})
}

func (t *Timer) signal(ctx context.Context, id platform.ProcessIdentity, sig syscall.Signal) error {
	_, err := within(ctx, t.o.ReplyTime, "the signal to a process", func(ctx context.Context) (struct{}, error) {
		return struct{}{}, t.o.Processes.Signal(ctx, id, sig)
	})
	return err
}

func (t *Timer) installed(ctx context.Context) (Guard, error) {
	g, err := within(ctx, t.o.ReplyTime, "the job", t.o.Job.Installed)
	if err != nil {
		return Guard{}, fmt.Errorf("look at the job of the safety timer: %w", err)
	}
	return g, nil
}

// removeJob gets as long as a program that must end, because the job can be this
// program itself.
func (t *Timer) removeJob(ctx context.Context, run contract.RunID) error {
	_, err := within(ctx, t.o.StopWait, "the removal of the job", func(ctx context.Context) (struct{}, error) {
		return struct{}{}, t.o.Job.Remove(ctx, run)
	})
	if err != nil {
		return fmt.Errorf("remove the job of the safety timer: %w", err)
	}
	return nil
}
