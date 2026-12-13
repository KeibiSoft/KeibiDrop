// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: A leg that received nothing through the whole failure count is a
// ABOUTME: friend that froze with its sockets open: a certain loss, not a busy link.

package session

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// countMonitor is silentMonitor with no other lane to the friend, so only the
// failure count gives a verdict, and with both of its verdicts counted.
func countMonitor(t *testing.T) (m *HealthMonitor, hb *waitingHeartbeatClient, out, far *SecureConn, silent, waits *int) {
	m, hb, out, far, _ = silentMonitor(t, false)
	silent, waits = new(int), new(int)
	m.OnSilentLost = func() { *silent++ }
	m.OnDisconnect = func() { *waits++ }
	return m, hb, out, far, silent, waits
}

// arrive delivers one message on out from far, through the counted path, and
// returns when the friend's write has ended: a test may call it again at once.
func arrive(t *testing.T, out, far *SecureConn) {
	wrote := make(chan error, 1)
	go func() { wrote <- far.WriteMessage([]byte("bulk data")) }()
	_, err := out.Read(make([]byte, 64)) // the counted path gRPC reads through
	require.NoError(t, err)
	require.NoError(t, <-wrote)
}

func ticks(m *HealthMonitor, n int) {
	for i := 0; i < n; i++ {
		m.tick()
	}
}

// A friend that froze answers nothing and sends nothing, with every socket
// open. The count is reached on a leg that received nothing since the failures
// began: a certain loss. Before, the verdict waited three more rounds on the
// transfer that was stuck on that leg, and the transfer was never ended.
func TestHealthMonitor_ALegSilentThroughTheCountIsACertainLoss(t *testing.T) {
	m, _, _, _, silent, waits := countMonitor(t)
	ticks(m, m.MaxFailures-1)
	require.Zero(t, *silent, "not before the count")
	m.tick()
	require.Equal(t, 1, *silent)
	require.Zero(t, *waits, "the verdict that waits on transfers is not given too")
	require.Equal(t, HealthDisconnected, m.Health())
	ticks(m, m.MaxFailures)
	require.Equal(t, 2, *silent, "given again every count while the leg stays silent")
}

// Bulk data that starves the heartbeats arrives on the leg all the time. Such
// a leg keeps the verdict that waits on its transfers.
func TestHealthMonitor_BytesDuringTheCountKeepTheVerdictThatWaits(t *testing.T) {
	m, hb, out, far, silent, waits := countMonitor(t)
	n := 0
	hb.during = func(context.Context) {
		if n++; n == m.MaxFailures-1 {
			arrive(t, out, far)
		}
	}
	ticks(m, m.MaxFailures)
	require.Zero(t, *silent)
	require.Equal(t, 1, *waits)
}

// What the leg received before the failures began, and while the first failed
// heartbeat waited, is the end of the traffic before the friend went quiet.
func TestHealthMonitor_BytesBeforeTheCountDoNotHideTheSilence(t *testing.T) {
	m, hb, out, far, silent, waits := countMonitor(t)
	arrive(t, out, far)
	n := 0
	hb.during = func(context.Context) {
		if n++; n == 1 {
			arrive(t, out, far)
		}
	}
	ticks(m, m.MaxFailures)
	require.Equal(t, 1, *silent)
	require.Zero(t, *waits)
}

// Each run of failures is judged on its own: bytes of an earlier run, which a
// heartbeat that answered ended, say nothing about this one.
func TestHealthMonitor_EachRunOfFailuresIsJudgedOnItsOwn(t *testing.T) {
	m, _, out, far, silent, waits := countMonitor(t)
	ticks(m, 2)
	arrive(t, out, far)
	m.consecutiveFails.Store(0) // a heartbeat answered
	ticks(m, m.MaxFailures)
	require.Equal(t, 1, *silent)
	require.Zero(t, *waits)
}

// A monitor with no certain verdict wired counts as before.
func TestHealthMonitor_WithoutTheSilentVerdictTheCountIsAsBefore(t *testing.T) {
	m, _, _, _, _, waits := countMonitor(t)
	m.OnSilentLost = nil
	ticks(m, m.MaxFailures)
	require.Equal(t, 1, *waits)
}

// A reconnect replaced the leg this monitor watched: its silence says nothing
// about the session that is there now.
func TestHealthMonitor_ALegAReconnectReplacedGivesNoSilentVerdict(t *testing.T) {
	m, _, _, _, silent, waits := countMonitor(t)
	m.session = &Session{} // its outbound leg is not the one the monitor holds
	ticks(m, m.MaxFailures)
	require.Zero(t, *silent)
	require.Equal(t, 1, *waits)
}
