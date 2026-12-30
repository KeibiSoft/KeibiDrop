// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"testing"

	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	"github.com/stretchr/testify/require"
)

// A knock is sealed with a key the two codes give, so anyone who holds both
// can send one. It never renames or re-kinds the saved contact.
func TestKnock_LeavesTheSavedContactAlone(t *testing.T) {
	kd := newTestKD(t)
	ab := testAddressBook(t, kd)
	friend := peerCodeN(1)
	require.NoError(t, ab.AddContact(identity.Contact{Name: "Bob", Fingerprint: friend, Trust: identity.TrustFriend,
		TheirName: "Bob laptop", Kind: session.KindDesktop}))

	kd.handleKnock(friend, knockBlob{Intent: IntentConnect, Name: "Someone else", Kind: session.KindPhone})

	c := ab.Lookup(friend)
	require.Equal(t, "Bob laptop", c.TheirName, "a knock renamed the contact")
	require.Equal(t, session.KindDesktop, c.Kind, "a knock changed the contact's kind")
	require.Len(t, kd.Requests(), 1, "the knock still shows its card")
}

// Once a session is up, the contact takes the name and kind its device sent
// in the handshake.
func TestRefreshContactName_TakesTheHandshakesNameAndKind(t *testing.T) {
	kd := newTestKD(t)
	ab := testAddressBook(t, kd)
	friend := peerCodeN(1)
	require.NoError(t, ab.AddContact(identity.Contact{Name: "Bob", Fingerprint: friend, Trust: identity.TrustFriend,
		TheirName: "Bob laptop", Kind: session.KindDesktop}))
	kd.session.SetExpectedPeerFingerprint(friend)
	kd.session.SetPeerInfo(session.ProtocolVersion, nil, "Bob desk", session.KindHeadless)

	kd.refreshContactName(kd.logger)

	c := ab.Lookup(friend)
	require.Equal(t, "Bob desk", c.TheirName)
	require.Equal(t, session.KindHeadless, c.Kind)
	require.Equal(t, "Bob", c.Name, "the label the person typed stays")
}
