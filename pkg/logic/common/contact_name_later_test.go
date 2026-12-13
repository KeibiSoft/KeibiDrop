// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
)

// An invite saves a device without a name. A name the person gives later
// (save-contact) must name it, so that name resolves; an empty label from a
// later invite or handshake keeps the name.
func TestSaveContact_ANameGivenLaterNamesTheSavedDevice(t *testing.T) {
	kd := busyKD(t, newKnockRelay(t), codeBob)
	require.NoError(t, kd.saveContact(codeAlice, "", "", "", identity.TrustMine))
	require.Equal(t, "", kd.AddressBook.Lookup(codeAlice).Name, "an invite saves no name")

	require.NoError(t, kd.saveContact(codeAlice, "laptop", "", "", identity.TrustMine))
	require.Equal(t, "laptop", kd.AddressBook.Lookup(codeAlice).Name)
	fp, err := kd.ResolveContact("laptop")
	require.NoError(t, err, "the given name resolves")
	require.Equal(t, codeAlice, fp)

	require.NoError(t, kd.saveContact(codeAlice, "", "Alice's MacBook", "", identity.TrustMine))
	require.Equal(t, "laptop", kd.AddressBook.Lookup(codeAlice).Name, "an empty label keeps the name")
	require.Equal(t, "Alice's MacBook", kd.AddressBook.Lookup(codeAlice).TheirName)
}
