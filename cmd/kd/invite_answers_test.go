// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/config"
	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
	"github.com/KeibiSoft/KeibiDrop/pkg/logic/common"
)

type fakeInviteWaiter struct{ starts, stops atomic.Int32 }

func (f *fakeInviteWaiter) Start()      { f.starts.Add(1) }
func (f *fakeInviteWaiter) StopIfIdle() { f.stops.Add(1) }

func answer(fp string) inviteResult { return inviteResult{ans: &common.InviteAnswer{Fingerprint: fp}} }

// An answer that arrives before kd invite-wait runs is still reported, and
// answers come out oldest first.
func TestDaemonInvites_AnswersBeforeTheCallAreKeptInOrder(t *testing.T) {
	d := &daemonInvites{waiter: &fakeInviteWaiter{}}
	d.put(answer("first"))
	d.put(answer("second"))
	require.True(t, d.pending())
	for _, want := range []string{"first", "second"} {
		ans, err := d.take(context.Background())
		require.NoError(t, err)
		require.Equal(t, want, ans.Fingerprint)
	}
	require.False(t, d.pending())
}

// A call that waits gets the answer that comes while it waits.
func TestDaemonInvites_AWaitingCallGetsTheNextAnswer(t *testing.T) {
	d := &daemonInvites{waiter: &fakeInviteWaiter{}}
	var got *common.InviteAnswer
	done := testkit.Go(func() (err error) { got, err = d.take(context.Background()); return err })
	testkit.Eventually(t, 5*time.Second, time.Millisecond, func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return len(d.waiting) == 1
	}, "invite-wait registered")
	d.put(answer("later"))
	require.NoError(t, done())
	require.Equal(t, "later", got.Fingerprint)
	require.False(t, d.pending(), "an answer given to a waiting call is not queued again")
}

// A call that gives up leaves the next answer for the next call.
func TestDaemonInvites_AGivenUpCallLeavesTheAnswerForTheNext(t *testing.T) {
	d := &daemonInvites{waiter: &fakeInviteWaiter{}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := d.take(ctx)
	require.ErrorIs(t, err, context.Canceled)
	d.put(answer("kept"))
	ans, err := d.take(context.Background())
	require.NoError(t, err)
	require.Equal(t, "kept", ans.Fingerprint)
}

// A failure reaches invite-wait like an answer.
func TestDaemonInvites_AFailureIsReported(t *testing.T) {
	d := &daemonInvites{waiter: &fakeInviteWaiter{}}
	boom := errors.New("relay refused")
	d.put(inviteResult{err: boom})
	_, err := d.take(context.Background())
	require.ErrorIs(t, err, boom)
}

// The queue keeps the newest answers when nobody asks.
func TestDaemonInvites_TheQueueIsBounded(t *testing.T) {
	d := &daemonInvites{waiter: &fakeInviteWaiter{}}
	for i := 0; i < maxQueuedInviteResults+5; i++ {
		d.put(answer(string(rune('a' + i))))
	}
	require.Len(t, d.queue, maxQueuedInviteResults)
	ans, err := d.take(context.Background())
	require.NoError(t, err)
	require.Equal(t, string(rune('a'+5)), ans.Fingerprint, "the oldest answers go first")
}

// kd invite starts the daemon's wait, so the other side's join connects with
// nobody running kd invite-wait; kd invite-cancel ends it; kd invite-wait
// reports an answer the daemon's wait already took.
func TestDispatchInvite_TheDaemonWaitsForTheAnswer(t *testing.T) {
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusCreated)
			return
		}
		w.WriteHeader(http.StatusNoContent) // no answer yet
	}))
	t.Cleanup(relay.Close)
	relayURL, err := url.Parse(relay.URL)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	port := nextTestPort()
	kd, err := common.NewKeibiDropWithIP(ctx, slog.New(slog.NewTextHandler(os.Stderr, nil)), false, relayURL,
		port, port+1, "", t.TempDir(), false, false, "::1")
	require.NoError(t, err)
	require.NoError(t, kd.EnablePersistentIdentity(t.TempDir(), common.EnableOpts{}))

	fake := &fakeInviteWaiter{}
	invites = &daemonInvites{waiter: fake}
	t.Cleanup(func() { invites = nil })

	resp := dispatchTest(kd, "invite", "--link", "--mine")
	require.True(t, resp.OK, "invite: %s", resp.Error)
	require.Equal(t, int32(1), fake.starts.Load(), "kd invite starts the daemon's wait")

	invites.put(answer("phone"))
	resp = dispatchTest(kd, "invite-wait")
	require.True(t, resp.OK, "invite-wait: %s", resp.Error)
	var got common.InviteAnswer
	require.NoError(t, json.Unmarshal(resp.Data, &got))
	require.Equal(t, "phone", got.Fingerprint)

	resp = dispatchTest(kd, "invite-cancel")
	require.True(t, resp.OK, "invite-cancel: %s", resp.Error)
	require.Equal(t, int32(1), fake.stops.Load(), "kd invite-cancel ends the wait when none is left")

	resp = dispatchTest(kd, "invite-wait")
	require.False(t, resp.OK, "invite-wait with no invite and no answer")
}

// A device of mine paired by an invite becomes the one to reconnect to after
// a restart, on the side that made the invite and on the side that joined; a
// friend never does.
func TestArmIfOwnDevice_OnlyOwnDevicesAreArmed(t *testing.T) {
	var armed []string
	old := armOwnDevice
	armOwnDevice = func(_ *common.KeibiDrop, fp string) error { armed = append(armed, fp); return nil }
	t.Cleanup(func() { armOwnDevice = old })

	require.NoError(t, armIfOwnDevice(nil, "laptop-fp", identity.TrustMine))
	require.NoError(t, armIfOwnDevice(nil, "friend-fp", identity.TrustFriend))
	require.NoError(t, armIfOwnDevice(nil, "", identity.TrustMine))
	require.Equal(t, []string{"laptop-fp"}, armed)
}

// The connect-on-start peer is never saved when it resolves to no contact:
// the next start could not arm it, and it would block every later choice.
func TestArmAutoConnect_RefusesAPeerThatIsNoContact(t *testing.T) {
	t.Setenv("KEIBIDROP_CONFIG_DIR", t.TempDir())
	kd := newTestKD(t)
	require.NoError(t, kd.EnablePersistentIdentity(t.TempDir(), common.EnableOpts{}))
	_, err := armAutoConnect(kd, "nobody")
	require.Error(t, err)
	cfg, err := config.Load()
	require.NoError(t, err)
	require.Equal(t, "", cfg.AutoConnectPeer, "nothing saved for a name that is no contact")
}
