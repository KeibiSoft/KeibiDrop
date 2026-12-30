// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: A direct reconnect where the responder joins after the initiator's
// ABOUTME: first attempt failed must still pair the legs of one attempt.

package tests

import (
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// mirrored reports whether a and b are the two ends of one TCP connection.
func mirrored(a, b net.Conn) bool {
	if a == nil || b == nil {
		return false
	}
	return a.LocalAddr().String() == b.RemoteAddr().String() &&
		a.RemoteAddr().String() == b.LocalAddr().String()
}

// TestReconnect_LateResponderPairsTheLiveLegs: the initiator loses its TCP
// legs and starts its reconnect at once. The responder still holds its
// verdict, as a transfer in flight holds it. The initiator's first attempt
// dials, gets no return leg in its accept window and fails. Then the
// responder joins. After both sides report reconnected, each outbound leg
// must be the other side's inbound leg.
func TestReconnect_LateResponderPairsTheLiveLegs(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping late-responder reconnect in short mode")
	}
	tp := SetupPeerPair(t, false)
	requireResilienceReady(t, tp)
	initiator, responder := rekeyRoles(t, tp)
	watcher := watchReconnect(tp)

	rekeyRoundTrip(t, tp.Bob, tp.BobSaveDir, tp.Alice, tp.AliceSaveDir,
		"pre-late.bin", []byte("baseline before the late-responder reconnect"))

	rm := initiator.ReconnectManager
	accept := rm.AcceptConn
	rm.AcceptConn = func(time.Duration) (net.Conn, error) { return accept(2 * time.Second) }

	responder.HealthMonitor.TransferStarted() // the responder holds its verdict
	// A silent link: no close reaches the responder, so its dead inbound leg
	// shows nothing (on loopback the close does arrive; this hides it).
	responder.HealthMonitor.OnInboundGone = nil
	initiator.HealthMonitor.MaxFailures = 1
	responder.HealthMonitor.MaxFailures = 1

	in, out := initiator.KDSvc.Session.BothConns()
	require.NotNil(t, in)
	require.NotNil(t, out)
	_ = in.Close()
	_ = out.Close()

	WaitForCondition(t, 30*time.Second, 50*time.Millisecond, func() bool {
		return rm.Attempts() >= 2
	}, "the initiator's first attempt to fail")
	t.Logf("initiator attempt 1 failed; responder joins now")
	responder.HealthMonitor.TransferEnded()

	watcher.awaitBoth(t, tp, 90*time.Second)

	iIn, iOut := initiator.KDSvc.Session.BothConns()
	rIn, rOut := responder.KDSvc.Session.BothConns()
	t.Logf("initiator out %v -> %v, responder in %v <- %v", iOut.LocalAddr(), iOut.RemoteAddr(), rIn.LocalAddr(), rIn.RemoteAddr())
	t.Logf("responder out %v -> %v, initiator in %v <- %v", rOut.LocalAddr(), rOut.RemoteAddr(), iIn.LocalAddr(), iIn.RemoteAddr())
	require.True(t, mirrored(iOut, rIn), "the initiator's outbound leg must be the responder's inbound leg")
	require.True(t, mirrored(rOut, iIn), "the responder's outbound leg must be the initiator's inbound leg")
}
