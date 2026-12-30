// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
//
// ABOUTME: InviteWaiter keeps one InviteAwait running while invites are open,
// ABOUTME: for an app that reports each answer as it comes (desktop, mobile).

package common

import (
	"context"
	"errors"
	"sync"
)

// InviteWaiter runs one InviteAwait loop at a time while invites are open. A
// loop that ends looks again under the lock, so an invite made while it was
// ending still gets a wait.
type InviteWaiter struct {
	parent   context.Context
	answered func(*InviteAnswer)
	failed   func(error)
	// await and open are kd.InviteAwait and the number of open invites; a
	// test swaps them.
	await func(context.Context) (*InviteAnswer, error)
	open  func() int

	mu     sync.Mutex
	cancel context.CancelFunc // the running loop's; nil when none runs
	ended  bool               // the engine stopped: no wait starts again
}

// NewInviteWaiter returns a waiter for kd's invites that lives as long as ctx.
// It reports each answer, and each failure other than an expiry or the
// engine's end.
func NewInviteWaiter(ctx context.Context, kd *KeibiDrop, answered func(*InviteAnswer), failed func(error)) *InviteWaiter {
	return &InviteWaiter{
		parent: ctx, answered: answered, failed: failed,
		await: kd.InviteAwait,
		open:  func() int { return len(kd.OpenInvites()) },
	}
}

// Start begins a wait unless one runs, the waiter's context or the engine
// ended, or no invite is open.
func (w *InviteWaiter) Start() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.startLocked()
}

// StopIfIdle ends the wait when no invite is open any more.
func (w *InviteWaiter) StopIfIdle() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cancel != nil && w.open() == 0 {
		w.cancel()
	}
}

func (w *InviteWaiter) startLocked() {
	if w.cancel != nil || w.ended || w.parent.Err() != nil || w.open() == 0 {
		return
	}
	ctx, cancel := context.WithCancel(w.parent)
	w.cancel = cancel
	go func() {
		ended := w.loop(ctx)
		w.mu.Lock()
		defer w.mu.Unlock()
		cancel()
		w.cancel = nil
		w.ended = w.ended || ended
		w.startLocked()
	}()
}

// loop waits while invites are open and reports whether the engine stopped.
func (w *InviteWaiter) loop(ctx context.Context) (ended bool) {
	for ctx.Err() == nil && w.open() > 0 {
		ans, err := w.await(ctx)
		switch {
		case err == nil:
			w.answered(ans)
		case ctx.Err() == nil && errors.Is(err, context.Canceled):
			// Shutdown ended the polls: the person quits, so report nothing
			// and do not wait again. The open invites stay for the next run.
			return true
		case ctx.Err() == nil && !errors.Is(err, ErrInviteExpired):
			w.failed(err)
		}
	}
	return false
}
