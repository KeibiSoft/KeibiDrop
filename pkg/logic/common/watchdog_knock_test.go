// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
)

func knockCount(r *knockRelay) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.knocks)
}

// The reconnect loop knocks an own device before it dials, so the device comes
// by itself even when it armed nothing; it never knocks a friend, for whom
// every knock is a prompt.
func TestWatchdogKnock_OnlyAnOwnDeviceIsKnocked(t *testing.T) {
	r := newKnockRelay(t)
	kd := busyKD(t, r, codeBob, "Alice", codeAlice, "Carol", codeCarol)
	require.NoError(t, kd.AddressBook.Update(codeAlice, func(c *identity.Contact) { c.Trust = identity.TrustMine }))
	require.NoError(t, kd.AddressBook.Update(codeCarol, func(c *identity.Contact) { c.Trust = identity.TrustFriend }))

	kd.watchdogKnock(codeCarol)
	require.Equal(t, 0, knockCount(r), "a friend gets no knock from the loop")

	kd.watchdogKnock(codeAlice)
	require.Equal(t, 1, knockCount(r), "an own device is knocked before the dial")
}
