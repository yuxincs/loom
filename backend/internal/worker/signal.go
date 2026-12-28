// Package worker coordinates background work recorded in SQLite.
package worker

import (
	"context"
	"time"
)

// SQLite owns the work. Each queue has one consumer and one buffered wakeup,
// including when a commit happens just before the consumer starts waiting.
type Signal chan struct{}

func NewSignal() Signal { return make(Signal, 1) }

// Notify coalesces wakeups when a worker is already scheduled.
func (ch Signal) Notify() {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// Wait returns false when the worker should exit. A negative delay
// waits indefinitely for a notification or cancellation.
func (ch Signal) Wait(ctx context.Context, delay time.Duration) bool {
	var due <-chan time.Time
	if delay >= 0 {
		t := time.NewTimer(delay)
		defer t.Stop()
		due = t.C
	}
	select {
	case <-ctx.Done():
		return false
	case <-ch:
	case <-due:
	}
	return ctx.Err() == nil
}
