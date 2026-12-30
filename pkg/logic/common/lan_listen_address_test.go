// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/stretchr/testify/require"
)

// A typed address ends a passive LAN listen before it writes the new peer: the
// listen reads the peer's address, port and code while it waits, and must never
// see half of a new peer.
func TestSetPeerDirectAddress_EndsAListenBeforeItWrites(t *testing.T) {
	if testing.Short() {
		t.Skip("a LAN listen on loopback")
	}
	alice, bob, stop := strangersLAN(t, false)
	defer stop()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	listen := testkit.Go(func() error { return bob.ListenLAN(ctx) })
	testkit.Eventually(t, 5*time.Second, 5*time.Millisecond, func() bool { return listenInFlight(bob) }, "bob waits for taps")

	require.NoError(t, bob.SetPeerDirectAddress("::1:"+strconv.Itoa(alice.InboundPort())))
	require.False(t, listenInFlight(bob), "the listen ended before the new peer was written")
	require.ErrorIs(t, testkit.Within(time.Second, "the listen has returned", listen), ErrConnectCancelled)
}

// Ending a listen leaves alone a connect that already ended it: only the
// listen's own connect is cancelled. done is closed, so stopListenLAN returns
// at once; the test is about what it cancels.
func TestStopListenLAN_LeavesAConnectThatEndedTheListen(t *testing.T) {
	kd := newBareKD()
	done := make(chan struct{})
	close(done)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	kd.mu.Lock()
	kd.lanListenDone = done
	kd.inflight = &inflightConnect{origin: originUser, abortCtx: ctx, abortCancel: cancel, done: make(chan struct{})}
	kd.mu.Unlock()

	kd.stopListenLAN()
	require.NoError(t, ctx.Err(), "the person's connect goes on")
	require.False(t, kd.connectCancelled.Load(), "and is not marked cancelled")
}

// The listen turns Local mode on only for itself. A person who turns Local mode
// off while the desktop waits for taps keeps it off.
func TestListenLAN_LeavesLocalModeAsThePersonSetIt(t *testing.T) {
	if testing.Short() {
		t.Skip("a LAN listen on loopback")
	}
	_, bob, stop := strangersLAN(t, false)
	defer stop()
	bob.IsLocalMode = true
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	listen := testkit.Go(func() error { return bob.ListenLAN(ctx) })
	testkit.Eventually(t, 5*time.Second, 5*time.Millisecond, func() bool { return listenInFlight(bob) }, "bob waits for taps")

	bob.IsLocalMode = false
	cancel()
	require.ErrorIs(t, testkit.Within(5*time.Second, "the listen ends", listen), context.Canceled)
	require.False(t, bob.IsLocalMode, "Local mode stays off")
}
