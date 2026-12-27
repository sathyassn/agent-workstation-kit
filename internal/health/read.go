package health

import (
	"context"
	"errors"
	"fmt"
	"time"
)

const (
	// DefaultLimit is how long one read may take.
	DefaultLimit = 20 * time.Second

	// readsAtOnce keeps the check light on a machine that is under load.
	readsAtOnce = 4
)

// Errors of a read that gave no answer of its own.
var (
	ErrNoAnswer = errors.New("it gave no answer in time")
	ErrFault    = errors.New("the program for it has a fault")
)

// Answer is what one read returned.
type Answer[T any] struct {
	Value T
	Err   error
}

// ReadAll runs every read and returns the answers in their order. A read that
// takes longer than limit or panics is an answer with an error, so one bad read
// never ends the others. Zero is DefaultLimit.
func ReadAll[T any](ctx context.Context, reads []func(context.Context) (T, error), limit time.Duration) []Answer[T] {
	if limit <= 0 {
		limit = DefaultLimit
	}
	answers := make([]Answer[T], len(reads))
	slots, done := make(chan struct{}, readsAtOnce), make(chan struct{})
	for i, read := range reads {
		go func() {
			slots <- struct{}{}
			answers[i] = readOne(ctx, read, limit)
			<-slots
			done <- struct{}{}
		}()
	}
	for range reads {
		<-done
	}
	return answers
}

// readOne does not wait longer than limit, also when read ignores its context.
// A read that is given up can end later; nobody uses its answer.
func readOne[T any](ctx context.Context, read func(context.Context) (T, error), limit time.Duration) Answer[T] {
	readCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	result := make(chan Answer[T], 1)
	go func() {
		var a Answer[T]
		defer func() {
			if fault := recover(); fault != nil {
				a = Answer[T]{Err: fmt.Errorf("%w: %v", ErrFault, fault)}
			}
			result <- a
		}()
		a.Value, a.Err = read(readCtx)
	}()
	select {
	case a := <-result:
		// An answer that the end of the time cut short is no answer.
		if readCtx.Err() == nil {
			return a
		}
	case <-readCtx.Done():
	}
	if err := ctx.Err(); err != nil {
		return Answer[T]{Err: fmt.Errorf("stopped: %w", err)}
	}
	return Answer[T]{Err: ErrNoAnswer}
}
