// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
// ABOUTME: An invite made while the last wait ends still gets a wait: the
// ABOUTME: ending wait looks again under the lock before it lets go.

package common

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/stretchr/testify/require"
)

// scriptedWaiter is an InviteWaiter over a scripted relay: each await reports
// its context on entered, and a cancelled await stays held until release.
func scriptedWaiter(t *testing.T, open *atomic.Int32) (*InviteWaiter, chan context.Context, chan struct{}) {
	t.Helper()
	entered := make(chan context.Context, 4)
	release := make(chan struct{})
	w := &InviteWaiter{
		parent:   t.Context(),
		answered: func(*InviteAnswer) {},
		failed:   func(error) {},
		open:     func() int { return int(open.Load()) },
		await: func(ctx context.Context) (*InviteAnswer, error) {
			entered <- ctx
			<-ctx.Done()
			<-release
			return nil, ctx.Err()
		},
	}
	return w, entered, release
}

func nextWait(entered chan context.Context, what string) (context.Context, error) {
	var ctx context.Context
	err := testkit.Within(5*time.Second, what, func() error {
		ctx = <-entered
		return nil
	})
	return ctx, err
}

// The last invite is cancelled and its wait ends; an invite made while that
// wait still holds its slot found the slot taken and started nothing. The
// ending wait then let go, and nobody waited for the new invite.
func TestInviteWaiter_InviteMadeWhileTheWaitEndsIsAwaited(t *testing.T) {
	var open atomic.Int32
	w, entered, release := scriptedWaiter(t, &open)

	open.Store(1)
	w.Start()
	first, err := nextWait(entered, "the first wait")
	require.NoError(t, err)

	open.Store(0)
	w.StopIfIdle()
	require.ErrorIs(t, first.Err(), context.Canceled, "the wait did not end")

	open.Store(1)
	w.Start()
	close(release)

	second, err := nextWait(entered, "a wait for the invite made while the last one ended")
	require.NoError(t, err)
	require.NoError(t, second.Err())
}

// The engine's Shutdown ends the invite polls, and the await returns
// context.Canceled while the waiter's context lives. The waiter reported it
// and awaited again at once, a busy loop until the app cancelled its context.
func TestInviteWaiter_EngineEndStopsTheWaitForGood(t *testing.T) {
	var awaits, failures atomic.Int32
	w := &InviteWaiter{
		parent:   t.Context(),
		answered: func(*InviteAnswer) {},
		failed:   func(error) { failures.Add(1) },
		open:     func() int { return 1 }, // the invite stays for the next run
		await: func(ctx context.Context) (*InviteAnswer, error) {
			if awaits.Add(1) == 1 {
				return nil, context.Canceled // the engine stopped
			}
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}

	w.Start()
	require.NoError(t, testkit.Poll(5*time.Second, time.Millisecond, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.cancel == nil || awaits.Load() > 1
	}, "the wait letting go after the engine stopped"))
	require.Equal(t, int32(1), awaits.Load(), "an await after the engine stopped")
	require.Zero(t, failures.Load(), "the engine's end was reported as a failure")

	// A new invite after the engine stopped starts no wait.
	w.Start()
	w.mu.Lock()
	running := w.cancel != nil
	w.mu.Unlock()
	require.False(t, running, "a wait started after the engine stopped")
}

// With no invite left when the wait ends, nothing starts again.
func TestInviteWaiter_NoOpenInviteNoWait(t *testing.T) {
	var open atomic.Int32
	w, entered, release := scriptedWaiter(t, &open)
	close(release)

	open.Store(1)
	w.Start()
	first, err := nextWait(entered, "the first wait")
	require.NoError(t, err)
	open.Store(0)
	w.StopIfIdle()
	require.ErrorIs(t, first.Err(), context.Canceled)

	// The slot is free once the loop let go: Start with no invite starts nothing.
	require.NoError(t, testkit.Poll(5*time.Second, time.Millisecond, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.cancel == nil
	}, "the ended wait letting go"))
	w.Start()
	select {
	case <-entered:
		t.Fatal("a wait started with no invite open")
	default:
	}
}
