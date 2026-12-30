// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: A pull that moves stands in for the heartbeat; a pull that receives
// ABOUTME: nothing does not, so a friend that froze during a download is noticed.

package session

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	kbc "github.com/KeibiSoft/KeibiDrop/pkg/crypto"
)

// pullMonitor is countMonitor with a pull in flight and its heartbeats counted.
func pullMonitor(t *testing.T) (m *HealthMonitor, out, far *SecureConn, beats, silent *int) {
	m, hb, out, far, silent, _ := countMonitor(t)
	beats = new(int)
	hb.during = func(context.Context) { *beats++ }
	m.TransferStarted()
	return m, out, far, beats, silent
}

// While a pull receives bytes, no heartbeat goes out: one behind bulk data
// would time out, and the data itself shows the friend is there.
func TestHealthMonitor_APullThatMovesStandsInForTheHeartbeat(t *testing.T) {
	m, out, far, beats, silent := pullMonitor(t)
	m.tick() // the first tick of the pull: nothing to compare with yet
	for i := 0; i < 2*m.MaxFailures; i++ {
		arrive(t, out, far)
		m.tick()
	}
	require.Zero(t, *beats)
	require.Zero(t, *silent)
	require.Zero(t, m.consecutiveFails.Load())
	require.Equal(t, HealthHealthy, m.Health())
}

// A friend that froze during a download sends nothing more. Before, the pull
// kept every heartbeat back for as long as it was open, so no verdict could
// come: the download stood still and the status said healthy. Now a tick
// with nothing received sends the heartbeat, and the count gives the silent
// verdict, which ends the calls on the leg.
func TestHealthMonitor_APullThatReceivesNothingDoesNotHideAFrozenFriend(t *testing.T) {
	m, out, far, beats, silent := pullMonitor(t)
	m.tick()
	arrive(t, out, far)
	m.tick() // still moving
	require.Zero(t, *beats)
	ticks(m, m.MaxFailures) // the friend froze: nothing arrives
	require.Equal(t, m.MaxFailures, *beats, "a heartbeat at every tick with nothing received")
	require.Equal(t, 1, *silent)
	require.Equal(t, HealthDisconnected, m.Health())
}

// A pull that moves again after a quiet tick takes the failures back.
func TestHealthMonitor_APullThatMovesAgainStartsTheCountAnew(t *testing.T) {
	m, out, far, _, silent := pullMonitor(t)
	m.tick()
	ticks(m, m.MaxFailures-1) // quiet, one short of the count
	arrive(t, out, far)
	m.tick() // it moves again
	require.Zero(t, m.consecutiveFails.Load())
	ticks(m, m.MaxFailures-1)
	require.Zero(t, *silent, "the earlier quiet ticks do not count towards this run")
}

// Each pull is compared with its own ticks only: the first tick of a new pull
// counts as moving, whatever the leg had received when the last pull ended.
func TestHealthMonitor_TheFirstTickOfEachPullCountsAsMoving(t *testing.T) {
	m, _, _, beats, _ := pullMonitor(t)
	m.tick() // pull 1, first tick
	m.TransferEnded()
	m.tick() // no pull: a heartbeat as always
	require.Equal(t, 1, *beats)
	m.TransferStarted()
	m.tick() // pull 2, first tick, and nothing arrived since pull 1
	require.Equal(t, 1, *beats, "no heartbeat at the first tick of the new pull")
	m.tick()
	require.Equal(t, 2, *beats, "the second quiet tick sends one")
}

// A quiet pull is still a pull: the keys are not rotated under it, though the
// session looks idle and is past the threshold.
func TestHealthMonitor_AQuietPullStillHoldsTheKeyRotationBack(t *testing.T) {
	testkit.Swap(t, RekeyBytesThreshold, 1)
	m, hb, _, _, _ := silentMonitor(t, false)
	// Past the threshold, as in the proactive-rekey test.
	sink := NewSecureConn(&writeSink{}, testkit.RandBytes(t, 32), kbc.CipherChaCha20, NoncePrefixInbound)
	_, err := sink.Write(testkit.RandBytes(t, 64))
	require.NoError(t, err)
	require.True(t, sink.ShouldRekey())
	m.inbound = sink
	m.RekeyEnabled = true
	rotations, beats := 0, 0
	m.OnRekeyNeeded = func() bool { rotations++; return true }
	hb.during = func(context.Context) { beats++ }
	m.TransferStarted()
	ticks(m, 3) // the second and third find nothing received
	require.Equal(t, 2, beats)
	require.Zero(t, rotations)
	m.TransferEnded()
	m.tick()
	require.Equal(t, 1, rotations, "idle, past the threshold and no pull: now it rotates")
}
