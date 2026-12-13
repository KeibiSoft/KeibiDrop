// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
)

// Every session the engine makes gets the handshake counters of its friend from
// the address book, on disk: the value a handshake will carry is saved before
// it leaves, and a confirmed value raises the mark, both surviving a reload. A
// friend that is not saved gets no counter and no rule.
func TestHandshakeCounters_WiredFromTheAddressBook(t *testing.T) {
	dir := t.TempDir()
	key, err := identity.GenerateMasterKey()
	require.NoError(t, err)
	src, err := identity.NewMasterKeySource(identity.KeySourceOpts{ConfigDir: dir, ExternalMaster: key})
	require.NoError(t, err)
	ab, err := identity.LoadAddressBook(dir, src)
	require.NoError(t, err)

	alice, bob := handshakenSessionPair(t)
	bobFP := bob.OwnFingerprint
	require.NoError(t, ab.Add("Bob", bobFP))
	require.NoError(t, ab.Save())
	kd := newBareKD()
	kd.AddressBook = ab

	s := &session.Session{}
	s.SetExpectedPeerFingerprint(bobFP)
	kd.stampSession(s)
	require.NotNil(t, s.HSCounterOut)
	require.NotNil(t, s.HSCounterIn)

	ctr, err := s.HSCounterOut()
	require.NoError(t, err)
	require.Equal(t, uint64(1), ctr)
	require.NoError(t, s.HSCounterIn(7, true))

	again, err := identity.LoadAddressBook(dir, src)
	require.NoError(t, err)
	c := again.Lookup(bobFP)
	require.NotNil(t, c)
	require.Equal(t, uint64(1), c.HSOut, "the outgoing value was on disk before use")
	require.Equal(t, uint64(7), c.HSIn, "the confirmed value is on disk")
	require.ErrorIs(t, s.HSCounterIn(7, false), identity.ErrHandshakeCounter)

	stranger := &session.Session{}
	stranger.SetExpectedPeerFingerprint(alice.OwnFingerprint) // not saved
	kd.stampSession(stranger)
	ctr, err = stranger.HSCounterOut()
	require.NoError(t, err)
	require.Zero(t, ctr)
	require.NoError(t, stranger.HSCounterIn(99, true))
}
