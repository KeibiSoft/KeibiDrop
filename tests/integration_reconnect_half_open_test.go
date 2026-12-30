// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: A session whose friend closed one TCP leg reconnects on both sides,
// ABOUTME: also on the side whose heartbeats still pass on its healthy leg.

package tests

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestReconnect_HalfOpenSessionRecovers: only the initiator's outbound leg
// dies. The initiator's heartbeats fail and it reconnects. The responder's
// heartbeats ride its own leg, which still works, so only its dead inbound
// leg can tell it the friend is gone. Before, it stayed "connected" and never
// accepted the initiator's dial, and the session never came back.
func TestReconnect_HalfOpenSessionRecovers(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping half-open reconnect in short mode")
	}
	tp := SetupPeerPair(t, false)
	requireResilienceReady(t, tp)
	initiator, _ := rekeyRoles(t, tp)
	watcher := watchReconnect(tp)

	rekeyRoundTrip(t, tp.Bob, tp.BobSaveDir, tp.Alice, tp.AliceSaveDir,
		"pre-half-open.bin", []byte("baseline before one leg dies"))

	_, out := initiator.KDSvc.Session.BothConns()
	require.NotNil(t, out)
	_ = out.Close() // the initiator's outbound leg is the responder's inbound leg

	watcher.awaitBoth(t, tp, 60*time.Second)
	rekeyRoundTrip(t, tp.Bob, tp.BobSaveDir, tp.Alice, tp.AliceSaveDir,
		"bob-after.bin", []byte("bob to alice after the half-open reconnect"))
	rekeyRoundTrip(t, tp.Alice, tp.AliceSaveDir, tp.Bob, tp.BobSaveDir,
		"alice-after.bin", []byte("alice to bob after the half-open reconnect"))
}
