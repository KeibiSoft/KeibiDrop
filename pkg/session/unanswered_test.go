// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: A friend that leaves a heartbeat unanswered and sends nothing is named
// ABOUTME: on the status line at once; a busy leg that starves heartbeats is not.

package session

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A friend that froze answers no heartbeat and sends nothing: unanswered from
// the first failed heartbeat (the status line said "slow link" until the
// verdict, about 20 s).
func TestHealthMonitor_AFrozenFriendIsUnansweredAtTheFirstMiss(t *testing.T) {
	m, _, _, _, _, _ := countMonitor(t)
	require.False(t, m.Unanswered(), "no heartbeat failed yet")
	ticks(m, 1)
	require.True(t, m.Unanswered(), "a heartbeat unanswered, and nothing arrived since")
}

// Bulk data that starves the heartbeats arrives on the leg: the friend is busy,
// not silent, and the status line must not say it stopped answering.
func TestHealthMonitor_ABusyLegIsNotUnanswered(t *testing.T) {
	m, _, out, far, _, _ := countMonitor(t)
	ticks(m, 1)
	arrive(t, out, far)
	require.False(t, m.Unanswered(), "bytes arrived after the failures began")
}
