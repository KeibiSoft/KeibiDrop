// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package identity

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The outgoing counter grows by one per handshake and is on disk before it is
// used: a reloaded book, as after a restart, goes on from where it was.
func TestHandshakeCounters_OutGrowsAndSurvivesAReload(t *testing.T) {
	dir, src := t.TempDir(), newTestMasterKeySource(t)
	ab, err := LoadAddressBook(dir, src)
	require.NoError(t, err)
	require.NoError(t, ab.Add("Bob", code(2)))
	require.NoError(t, ab.Save())
	for want := uint64(1); want <= 2; want++ {
		got, err := ab.NextHandshakeCounter(code(2))
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	again, err := LoadAddressBook(dir, src)
	require.NoError(t, err)
	got, err := again.NextHandshakeCounter(code(2))
	require.NoError(t, err)
	require.Equal(t, uint64(3), got, "a restart must not send a value twice")
}

// A received counter must be above the last one confirmed: a replay (the same
// value, or an older one) is refused, also after a reload, and so is a contact
// that counted once and now sends none. Only a commit raises the mark.
func TestHandshakeCounters_InRefusesAReplay(t *testing.T) {
	dir, src := t.TempDir(), newTestMasterKeySource(t)
	ab, err := LoadAddressBook(dir, src)
	require.NoError(t, err)
	require.NoError(t, ab.Add("Bob", code(2)))
	require.NoError(t, ab.Save())

	require.NoError(t, ab.CheckHandshakeCounter(code(2), 0, false), "a contact that never counted may send none")
	require.NoError(t, ab.CheckHandshakeCounter(code(2), 5, true))
	require.ErrorIs(t, ab.CheckHandshakeCounter(code(2), 5, false), ErrHandshakeCounter, "the same value again")
	require.ErrorIs(t, ab.CheckHandshakeCounter(code(2), 4, false), ErrHandshakeCounter, "an older value")
	require.ErrorIs(t, ab.CheckHandshakeCounter(code(2), 0, false), ErrHandshakeCounter, "a counting contact sending none")
	require.NoError(t, ab.CheckHandshakeCounter(code(2), 6, false), "a check alone records nothing")
	require.NoError(t, ab.CheckHandshakeCounter(code(2), 6, false))

	again, err := LoadAddressBook(dir, src)
	require.NoError(t, err)
	require.ErrorIs(t, again.CheckHandshakeCounter(code(2), 5, false), ErrHandshakeCounter, "the mark survives a restart")
	require.NoError(t, again.CheckHandshakeCounter(code(2), 6, true))
	require.ErrorIs(t, again.CheckHandshakeCounter(code(2), 6, false), ErrHandshakeCounter)
}

// A friend that is not saved has no counter: none is sent, none is required.
func TestHandshakeCounters_NotSavedHasNoRule(t *testing.T) {
	ab, err := LoadAddressBook(t.TempDir(), newTestMasterKeySource(t))
	require.NoError(t, err)
	got, err := ab.NextHandshakeCounter(code(3))
	require.NoError(t, err)
	require.Zero(t, got)
	require.NoError(t, ab.CheckHandshakeCounter(code(3), 0, true))
	require.NoError(t, ab.CheckHandshakeCounter(code(3), 99, true))
}
