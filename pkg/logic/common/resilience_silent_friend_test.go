// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: A friend that froze with its sockets open: the verdict starts the
// ABOUTME: reconnect through a fetch in flight and ends the calls on the dead leg.

package common

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/connectivity"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
)

// A read was waiting on the friend when it froze. The transport is up (the
// sockets are open), so the heartbeat verdict used to wait on that very read
// three times and then leave it on the dead leg until the friend came back.
// The silent verdict starts the reconnect at once and closes the TCP client,
// so the read ends with its error.
func TestSilentFriend_StartsTheReconnectAndEndsTheCallsOnTheLeg(t *testing.T) {
	cc := liveTransport(t)
	kd := verdictKD(t, cc) // a fetch is in flight
	events := collectEvents(kd)
	kd.onSilentFriend()
	require.Equal(t, session.ReconnectStateReconnecting, kd.ReconnectManager.State())
	require.Zero(t, kd.disconnectDeferrals.Load(), "no round of waiting on the stuck fetch")
	require.Equal(t, connectivity.Shutdown, cc.GetState(), "the calls on the silent leg end now")
	require.Equal(t, []string{"reconnecting:health_timeout"}, *events)
}

// After a goodbye, or while this side tears the session down, the silence is
// the session ending: no reconnect, and the client is left to the teardown.
func TestSilentFriend_AfterGoodbyeOrInTeardownDoesNothing(t *testing.T) {
	for name, set := range map[string]func(*KeibiDrop){
		"the friend said goodbye": func(kd *KeibiDrop) { kd.peerLeaving.Store(true) },
		"this side tears down":    func(kd *KeibiDrop) { kd.tearingDown.Store(true) },
	} {
		t.Run(name, func(t *testing.T) {
			cc := liveTransport(t)
			kd := verdictKD(t, cc)
			set(kd)
			kd.onSilentFriend()
			require.Equal(t, session.ReconnectStateConnected, kd.ReconnectManager.State())
			require.NotEqual(t, connectivity.Shutdown, cc.GetState())
		})
	}
}

// The monitor gives the verdict again while the leg stays silent. Once the
// reconnect owns the session, a later one closes nothing: the client that is
// there then may be the new session's.
func TestSilentFriend_AVerdictTheReconnectAlreadyOwnsClosesNothing(t *testing.T) {
	kd := verdictKD(t, liveTransport(t))
	kd.onSilentFriend()
	require.Equal(t, session.ReconnectStateReconnecting, kd.ReconnectManager.State())
	next := liveTransport(t)
	kd.mu.Lock()
	kd.grpcClientConn = next
	kd.mu.Unlock()
	kd.onSilentFriend()
	require.NotEqual(t, connectivity.Shutdown, next.GetState(), "the new session's client is not this verdict's to close")
}

// disconnect says whether it handed the session to the reconnect: a verdict
// that waits on a transfer did not, and neither did one that came second.
func TestDisconnect_SaysWhetherItHandedTheSessionOver(t *testing.T) {
	kd := verdictKD(t, liveTransport(t))
	require.False(t, kd.disconnect("health_timeout", false, nil), "it waits on the fetch in flight")
	require.True(t, kd.disconnect("health_timeout", true, nil), "a certain verdict hands over")
	require.False(t, kd.disconnect("health_timeout", true, nil), "the reconnect owns the session now")
}

// Every monitor the engine builds carries the verdict, the first one and the
// ones a reconnect rebuilds.
func TestSilentFriend_WiredIntoTheMonitor(t *testing.T) {
	kd := &KeibiDrop{logger: testkit.TestLogger(t)}
	require.NotNil(t, kd.newConfiguredHealthMonitor(nil, nil, kd.logger).OnSilentLost)
}
