// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
// ABOUTME: An invite made while the last wait ends still gets a wait: the
// ABOUTME: ending wait looks again under the lock before it lets go.

package common

import (
	"context"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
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

// An invite made in the moment a wait starts wakes it: the wake is kept until
// the wait listens.
func TestInviteWake_BeforeTheFirstWaitIsKept(t *testing.T) {
	kd := &KeibiDrop{}
	kd.wakeInviteAwait()
	_, _, wake := kd.takeInvitePoll(t.Context(), nil)
	select {
	case <-wake:
	default:
		t.Fatal("the wake was lost")
	}
}

// Closing an invite uses up its one answer on the relay, and the poll of this
// device can read that answer before the invite is forgotten here. Nobody
// answered: there is no failure to report and no request to raise.
func TestInviteAwait_OurOwnClosingIsNoAnswer(t *testing.T) {
	st, err := inviteStateFrom(inviteRecord{Kind: PeerInputTyped, Secret: "K7F3Q9ZD", ExpiresAt: time.Now().Add(time.Hour)})
	require.NoError(t, err)
	kd := &KeibiDrop{
		logger:      testkit.TestLogger(t),
		invites:     map[string]*inviteState{st.id: st},
		invitePolls: map[string]*invitePoll{st.id: {done: true, blob: inviteClosedBlob}},
	}
	_, err = kd.InviteAwait(t.Context())
	require.ErrorIs(t, err, ErrInviteExpired, "no invite is left, and nothing was refused")
	require.Empty(t, kd.invites)
}

// The relay takes ten invite requests of one address at once, then one every two
// seconds. A request over the limit goes again; any other refusal is an answer.
func TestInviteCall_AsksAgainWhileTheRelayIsBusy(t *testing.T) {
	testkit.Swap(t, inviteRetryPause, time.Millisecond)
	for _, tc := range []struct {
		name     string
		statuses []int // one per request, the last one for all after it
		limit    time.Duration
		requests int32 // 0: more than one
		wantErr  error
	}{
		{"one too many, twice", []int{429, 429, 200}, time.Minute, 3, nil},
		{"too many connections", []int{503, 200}, time.Minute, 2, nil},
		{"a closed invite", []int{409, 200}, time.Minute, 1, ErrInviteUsed},
		{"never let through", []int{429}, 50 * time.Millisecond, 0, ErrRateLimitHit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked atomic.Int32
			kd := newBareKD(relayedBy(t, func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				require.JSONEq(t, `{"blob":"x"}`, string(body), "each try carries the whole request")
				n := int(asked.Add(1))
				w.WriteHeader(tc.statuses[min(n, len(tc.statuses))-1])
				_, _ = w.Write([]byte("the answer"))
			}))
			got, err := kd.inviteCall(t.Context(), tc.limit, http.MethodPost, "invite/answer", "id", map[string]any{"blob": "x"})
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
				require.Equal(t, "the answer", string(got))
			}
			if tc.requests == 0 {
				require.Greater(t, asked.Load(), int32(1))
			} else {
				require.Equal(t, tc.requests, asked.Load())
			}
		})
	}
}

// While the relay refuses the answer, a cancel ends the call at once. It is not
// an answer that arrives, or a connect that starts, a minute after the cancel.
func TestInviteAnswer_CancelEndsTheTries(t *testing.T) {
	testkit.Swap(t, inviteRetryPause, time.Hour)
	var asked atomic.Int32
	kd := newBareKD(relayedBy(t, func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	st, err := inviteStateFrom(inviteRecord{Kind: PeerInputTyped, Secret: "K7F3Q9ZD", ExpiresAt: time.Now().Add(time.Hour)})
	require.NoError(t, err)
	st.peer.Fingerprint = codeAlice
	kd.session, err = session.InitSession(testkit.DiscardLogger(), 0, 0)
	require.NoError(t, err)

	answer := testkit.Go(func() error { return kd.inviteAnswer(st) })
	testkit.Eventually(t, 5*time.Second, time.Millisecond, func() bool { return asked.Load() == 1 }, "the first try")
	kd.NotifyDisconnect()
	require.NoError(t, testkit.Within(5*time.Second, "the cancelled answer", func() error {
		require.ErrorIs(t, answer(), ErrConnectCancelled)
		return nil
	}))
	require.Equal(t, int32(1), asked.Load())
}
