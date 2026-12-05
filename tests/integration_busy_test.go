// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
//
// ABOUTME: Busy, like a phone call, with devices on a relay: the other invites
// ABOUTME: stay open, and a caller hears busy in seconds, not at its timeout.

package tests

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
	"github.com/KeibiSoft/KeibiDrop/pkg/logic/common"
	"github.com/stretchr/testify/require"
)

// The first answer to an invite ended every other open invite, so a second
// link sent to a second person died without a word.
func TestInvite_TwoOpenInvitesEachGetTheirAnswer(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping in short mode")
	}
	w := newPairingWorld(t, 120*time.Second)
	alice := w.device("Alice")
	bob := w.device("Bob")
	carol := w.device("Carol")

	first, err := alice.kd.InviteCreate(common.InviteFormLink, identity.TrustFriend)
	require.NoError(t, err)
	second, err := alice.kd.InviteCreate(common.InviteFormLink, identity.TrustFriend)
	require.NoError(t, err)

	for _, tc := range []struct {
		who  *pairingPeer
		link string
		open []string
	}{
		{bob, first.Link, []string{second.ID}},
		{carol, second.Link, []string{}},
	} {
		offer, err := tc.who.kd.InviteJoin(tc.link)
		require.NoError(t, err)
		go func() { _ = tc.who.kd.AcceptRequest(offer.Fingerprint) }()
		ans, err := alice.kd.InviteAwait(w.ctx)
		require.NoError(t, err)
		require.Equal(t, tc.who.fp(), ans.Fingerprint)
		require.Equal(t, tc.open, alice.kd.OpenInvites(), "the invites still open after %s's answer", tc.who.name)
	}
}

// pairInSession connects a and b through an invite from a, as a person would.
func pairInSession(t *testing.T, w *pairingWorld, a, b *pairingPeer) {
	t.Helper()
	inv, err := a.kd.InviteCreate(common.InviteFormLink, identity.TrustFriend)
	require.NoError(t, err)
	offer, err := b.kd.InviteJoin(inv.Link)
	require.NoError(t, err)
	await := testkit.Go(func() error { _, err := a.kd.InviteAwait(w.ctx); return err })
	go func() { _ = b.kd.AcceptRequest(offer.Fingerprint) }()
	require.NoError(t, await())
	a.waitEvent(t, "connect_request:", 10*time.Second)
	require.NoError(t, a.kd.AcceptRequest(b.fp()))
	waitRunning(t, 60*time.Second, a, b)
}

// callHearsBusy runs a call and wants the busy word well before the connect
// timeout (common.Timeout, ten minutes).
func callHearsBusy(what string, call func() error) error {
	return testkit.Within(30*time.Second, what, func() error {
		if err := call(); !errors.Is(err, common.ErrFriendBusy) {
			return fmt.Errorf("%s returned %v, want the busy word", what, err)
		}
		return nil
	})
}

// While Alice is in a session with Carol, Bob's answer to her invite and his
// knock waited out the connect timeout; now each hears busy in seconds. The
// invite asks for a device of hers, so no prompt is owed and Bob is saved at
// once: his knock then reaches her.
func TestBusy_CallerHearsBusyDuringASession(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping in short mode")
	}
	old := common.PresenceHeartbeatInterval
	common.PresenceHeartbeatInterval = 2 * time.Second
	t.Cleanup(func() { common.PresenceHeartbeatInterval = old })
	w := newPairingWorld(t, 180*time.Second)
	alice := w.device("Alice")
	bob := w.device("Bob")
	carol := w.device("Carol")
	pairInSession(t, w, alice, carol)

	inv, err := alice.kd.InviteCreate(common.InviteFormLink, identity.TrustMine)
	require.NoError(t, err)
	offer, err := bob.kd.InviteJoin(inv.Link)
	require.NoError(t, err)
	await := testkit.Go(func() error { _, err := alice.kd.InviteAwait(w.ctx); return err })
	require.NoError(t, callHearsBusy("Bob's answer to the invite", func() error {
		return bob.kd.AcceptInvite(offer.Fingerprint, true)
	}))
	require.NoError(t, await())
	c := alice.kd.AddressBook.Lookup(bob.fp())
	require.NotNil(t, c, "a device of hers is saved at once")
	require.Equal(t, identity.TrustMine, c.Trust)

	require.NoError(t, callHearsBusy("Bob's knock to connect", func() error {
		return bob.kd.ConnectToContact(alice.fp())
	}))

	require.True(t, alice.kd.IsRunning() && carol.kd.IsRunning(), "the session with Carol ended")
	reqs := alice.kd.Requests()
	require.Len(t, reqs, 1, "Alice sees who tried")
	require.Equal(t, bob.fp(), reqs[0].Fingerprint)
}
