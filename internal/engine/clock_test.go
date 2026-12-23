package engine

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestCancelGraceWithFakeClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const grace = time.Minute
		e := &Engine{opts: Options{Grace: grace}}
		ctx, cancel := context.WithCancel(t.Context())
		step, finish := e.withGrace(ctx)
		defer finish()
		cancel()
		synctest.Wait()
		time.Sleep(grace - time.Nanosecond)
		synctest.Wait()
		if err := context.Cause(step); err != nil {
			t.Fatalf("cancelled before the grace period: %v", err)
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if err := context.Cause(step); !errors.Is(err, ErrCancelled) {
			t.Fatalf("at the grace deadline, cause = %v", err)
		}
	})
}
