// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"net/http"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	"github.com/stretchr/testify/require"
)

// busyWithFriend is an engine in a session with a friend, its link up, with
// two contacts: the friend and a device of mine.
func busyWithFriend(t *testing.T) (kd *KeibiDrop, friend, mine string) {
	t.Helper()
	kd = newTestKD(t)
	ab := testAddressBook(t, kd)
	friend, mine = peerCodeN(1), peerCodeN(2)
	require.NoError(t, ab.AddContact(identity.Contact{Name: "friend", Fingerprint: friend, Trust: identity.TrustFriend}))
	require.NoError(t, ab.AddContact(identity.Contact{Name: "my phone", Fingerprint: mine, Trust: identity.TrustMine}))
	kd.session.SetExpectedPeerFingerprint(friend)
	kd.running.Store(true)
	t.Cleanup(func() { kd.running.Store(false) })
	return kd, friend, mine
}

// What a knock from one of my own devices runs (handleKnock, decideAuto ->
// connectToContactNoKnock) while a session with a friend is up.
func TestConnectToAnotherContact_LeavesARunningSessionsPeer(t *testing.T) {
	kd, friend, mine := busyWithFriend(t)
	require.Equal(t, decideAuto, kd.decide(mine, false), "a knock from my own device connects with no prompt")

	err := kd.connectToContactNoKnock(mine)
	require.ErrorIs(t, err, ErrConnectedElsewhere, "the connect is refused: disconnect first")
	require.Equal(t, friend, kd.session.PeerFingerprint(), "the running session's peer changed to the device that knocked")
	require.Equal(t, friend, kd.connectedPeer())
}

// A knock from one of my own devices during a session with a friend raises a
// card and connects nothing. Its accept says to disconnect first, and the card
// stays, so the person can accept it after the disconnect.
func TestKnockFromMyDevice_DuringAnotherSessionRaisesACard(t *testing.T) {
	kd, friend, mine := busyWithFriend(t)

	kd.handleKnock(mine, knockBlob{Intent: IntentConnect})

	reqs := kd.Requests()
	require.Len(t, reqs, 1, "the knock shows a card instead of connecting")
	require.Equal(t, mine, reqs[0].Fingerprint)
	require.ErrorIs(t, kd.AcceptRequest(mine), ErrConnectedElsewhere)
	require.Len(t, kd.Requests(), 1, "the card stays for an accept after the disconnect")
	require.Equal(t, friend, kd.connectedPeer())
}

// An invite answered by a device of mine connects with no prompt, except
// during a session with someone else: then a card asks the person.
func TestInviteAnsweredByMyDevice_DuringAnotherSessionRaisesACard(t *testing.T) {
	kd, friend, mine := busyWithFriend(t)

	ans, err := kd.answerArrived(&inviteState{trust: identity.TrustMine, form: InviteFormLink},
		inviteBlob{Fingerprint: mine, Name: "my phone"})
	require.NoError(t, err)
	require.False(t, ans.Auto, "nothing connects by itself during another session")
	require.Len(t, kd.Requests(), 1, "a card asks the person")
	require.ErrorIs(t, kd.AcceptRequest(mine), ErrConnectedElsewhere)
	require.Equal(t, friend, kd.connectedPeer())
}

// A person or an agent who registers another code while the link is up is
// told to disconnect first, and the session keeps its peer.
func TestAddPeerFingerprint_RefusedWhileALinkIsUpWithSomeoneElse(t *testing.T) {
	kd, friend, mine := busyWithFriend(t)

	require.ErrorIs(t, kd.AddPeerFingerprint(mine), ErrConnectedElsewhere)
	require.Equal(t, friend, kd.connectedPeer())
	require.NoError(t, kd.AddPeerFingerprint(friend), "the same peer again changes nothing")
}

// A person's connect to a contact during a session with someone else sends no
// knock: a device of mine would connect at once to a device that cannot take
// it.
func TestConnectToContact_DuringAnotherSessionKnocksNobody(t *testing.T) {
	kd, friend, mine := busyWithFriend(t)
	relay, hits := countingRelay(t)
	kd.Identity = &identity.DeviceIdentity{Fingerprint: kd.session.OwnFingerprint}
	kd.RelayEndoint = relay
	kd.relayClient = http.DefaultClient

	require.ErrorIs(t, kd.ConnectToContact(mine), ErrConnectedElsewhere)
	require.Zero(t, hits.Load(), "no knock went out")
	require.Equal(t, friend, kd.connectedPeer())
}

// A session whose reconnect retries or gave up has no link: a new code still
// replaces its peer, and the connect that follows supersedes it.
func TestAddPeerFingerprint_ANewCodeReplacesASessionWithNoLink(t *testing.T) {
	for _, state := range []session.ReconnectState{session.ReconnectStateReconnecting, session.ReconnectStateGaveUp} {
		t.Run(state.String(), func(t *testing.T) {
			relay, _ := countingRelay(t)
			kd := linklessKD(t, relay, peerCodeN(1), state)
			require.NoError(t, kd.AddPeerFingerprint(peerCodeN(2)))
			require.Equal(t, peerCodeN(2), kd.connectedPeer())
		})
	}
}
