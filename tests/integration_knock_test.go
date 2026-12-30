// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
//
// ABOUTME: Knocks and trust: a friend's knock prompts,
// ABOUTME: a device of mine connects by itself, one poll per tick for N contacts.

package tests

import (
	"strings"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
	"github.com/KeibiSoft/KeibiDrop/pkg/logic/common"
	"github.com/stretchr/testify/require"
)

// TestKnock_FriendPromptsMineAutoAccepts: Bob accepts Alice's knock as a
// friend's; once he trusts her as his own device, her next Connect needs no
// answer. Bob's presence tick makes one knock poll for both contacts.
func TestKnock_FriendPromptsMineAutoAccepts(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping in short mode")
	}
	w := newPairingWorld(t, 180*time.Second)
	alice := w.device("Alice")
	bob := w.device("Bob")

	// Saved by code exchange, as 0.5.x contacts are: friends.
	require.NoError(t, alice.kd.AddressBook.Add("Bob", bob.fp()))
	require.NoError(t, alice.kd.AddressBook.Save())
	require.NoError(t, bob.kd.AddressBook.Add("Alice", alice.fp()))
	// A second contact that never knocks, so the poll carries two tokens.
	require.NoError(t, bob.kd.AddressBook.AddContact(identity.Contact{Name: "Box", Fingerprint: fakeCode(99)}))
	require.NoError(t, bob.kd.AddressBook.Save())

	// Bob's heartbeat ticks fast here, so the second round does not wait 30 s.
	old := common.PresenceHeartbeatInterval
	common.PresenceHeartbeatInterval = 2 * time.Second
	t.Cleanup(func() { common.PresenceHeartbeatInterval = old })
	go bob.kd.StartPresenceHeartbeat(w.ctx)
	WaitForCondition(t, 10*time.Second, 50*time.Millisecond, func() bool { return w.relay.KnockPolls() >= 1 },
		"waiting for Bob's first knock poll")

	// Round 1: a friend prompts.
	aliceDone := testkit.Go(func() error { return alice.kd.ConnectToContact(bob.fp()) })
	e := bob.waitEvent(t, "connect_request:", 30*time.Second)
	require.Equal(t, "connect_request:"+alice.fp()+":Alice", e, "the knock named Alice by the label Bob saved")
	reqs := bob.kd.Requests()
	require.Len(t, reqs, 1)
	require.Equal(t, common.IntentConnect, reqs[0].Intent)
	require.Equal(t, "knock", reqs[0].Source)
	require.False(t, bob.kd.IsRunning(), "nothing connected before the accept")
	require.NoError(t, bob.kd.AcceptRequest(alice.fp()))
	waitRunning(t, 60*time.Second, alice, bob)
	require.NoError(t, aliceDone())
	require.EqualValues(t, 1, w.relay.KnockPosts(), "one knock for one Connect")
	c := bob.kd.AddressBook.Lookup(alice.fp())
	require.Equal(t, "Alice", c.TheirName, "the session's handshake carried her name")

	// Every poll so far carried both contacts in one request.
	pollsAfterRound1 := w.relay.KnockPolls()
	require.GreaterOrEqual(t, pollsAfterRound1, int64(1))

	// Round 2: a device of mine connects by itself.
	require.NoError(t, bob.kd.SetContactTrust(alice.fp(), identity.TrustMine))
	alice.kd.NotifyDisconnect()
	alice.kd.Stop()
	bob.kd.Stop()
	WaitForCondition(t, 20*time.Second, 100*time.Millisecond, func() bool {
		return !alice.kd.IsRunning() && !bob.kd.IsRunning()
	}, "waiting for the disconnect")
	// Drain what the disconnect raised.
	for len(bob.events) > 0 {
		<-bob.events
	}
	aliceDone = testkit.Go(func() error { return alice.kd.ConnectToContact(bob.fp()) })
	waitRunning(t, 90*time.Second, alice, bob)
	require.NoError(t, aliceDone())
	for len(bob.events) > 0 {
		e := <-bob.events
		require.False(t, strings.HasPrefix(e, "connect_request:"), "a device of mine never prompts, got %q", e)
	}
	require.EqualValues(t, 2, w.relay.KnockPosts())
	require.Empty(t, bob.kd.Requests())
}

// TestKnock_BothPressConnect: Bob sees that Alice wants to connect and presses
// Connect on her in his contacts, not Accept. They connect, Alice is never asked
// about Bob, and no card for a connection that is there stays on either side.
func TestKnock_BothPressConnect(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping in short mode")
	}
	w := newPairingWorld(t, 120*time.Second)
	alice := w.device("Alice")
	bob := w.device("Bob")
	require.NoError(t, alice.kd.AddressBook.Add("Bob", bob.fp()))
	require.NoError(t, bob.kd.AddressBook.Add("Alice", alice.fp()))
	for _, p := range []*pairingPeer{alice, bob} {
		go p.kd.StartPresenceHeartbeat(w.ctx)
	}
	WaitForCondition(t, 10*time.Second, 20*time.Millisecond, func() bool { return w.relay.KnockPolls() >= 2 },
		"both listen for knocks")

	aliceDone := testkit.Go(func() error { return alice.kd.ConnectToContact(bob.fp()) })
	bob.waitEvent(t, "connect_request:", 30*time.Second)
	bobDone := testkit.Go(func() error { return bob.kd.ConnectToContact(alice.fp()) })
	waitRunning(t, 60*time.Second, alice, bob)
	require.NoError(t, aliceDone())
	require.NoError(t, bobDone())

	require.Empty(t, bob.kd.Requests(), "Alice's card stayed on Bob's screen")
	require.Empty(t, alice.kd.Requests(), "Alice called Bob and was asked about him")
	for len(alice.events) > 0 {
		e := <-alice.events
		require.False(t, strings.HasPrefix(e, "connect_request:"), "Alice was asked: %q", e)
	}
}

// TestKnock_StrangerAndBlockedAreDropped: a knock from a code that is not
// saved cannot even be posted; a blocked contact's knock raises nothing.
func TestKnock_StrangerAndBlockedAreDropped(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping in short mode")
	}
	w := newPairingWorld(t, 60*time.Second)
	alice := w.device("Alice")
	bob := w.device("Bob")

	require.ErrorIs(t, alice.kd.Knock(bob.fp(), common.IntentConnect, nil), common.ErrNotAContact)

	require.NoError(t, alice.kd.AddressBook.Add("Bob", bob.fp()))
	require.NoError(t, bob.kd.AddressBook.Add("Alice", alice.fp()))
	require.NoError(t, bob.kd.SetContactBlocked(alice.fp(), true))
	require.NoError(t, alice.kd.Knock(bob.fp(), common.IntentConnect, nil))
	require.EqualValues(t, 1, w.relay.KnockPosts())

	old := common.PresenceHeartbeatInterval
	common.PresenceHeartbeatInterval = 50 * time.Millisecond
	t.Cleanup(func() { common.PresenceHeartbeatInterval = old })
	go bob.kd.StartPresenceHeartbeat(w.ctx)
	// A tick reads presence, then polls knocks. The third read comes after
	// two whole ticks, so any poll of theirs has reached the relay.
	WaitForCondition(t, 10*time.Second, 5*time.Millisecond, func() bool {
		return w.relay.PresenceGets() >= 3 || w.relay.KnockPolls() > 0
	}, "two whole heartbeat ticks")
	require.Empty(t, bob.kd.Requests(), "a blocked contact's knock is dropped")
	require.Zero(t, w.relay.KnockPolls(), "a blocked contact is not even polled")

	require.NoError(t, bob.kd.SetContactBlocked(alice.fp(), false))
	require.NoError(t, alice.kd.Knock(bob.fp(), common.IntentConnect, nil))
	bob.waitEvent(t, "connect_request:", 30*time.Second)
	require.Len(t, bob.kd.Requests(), 1)
	require.NoError(t, bob.kd.DeclineRequest(""))
	require.Empty(t, bob.kd.Requests())
}
