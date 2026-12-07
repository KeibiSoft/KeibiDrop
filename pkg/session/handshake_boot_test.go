// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package session

import (
	"fmt"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/stretchr/testify/require"
)

// The receiver learns the sender's per-start id from its flight, so a new id
// on a reconnect can tell it that the sender restarted.
func TestHandshakeCarriesTheBootID(t *testing.T) {
	boot := NewBootID()
	alice, _ := protocolPair(t, func(_, bob *Session) { bob.OwnBoot = boot })
	require.Equal(t, boot, alice.PeerBoot())
}

// A sender with no id (a 0.5.x peer) puts nothing on the wire, and the
// receiver reads no id.
func TestHandshakeWithoutABootIDReadsNone(t *testing.T) {
	alice, _ := protocolPair(t, nil)
	require.Empty(t, alice.PeerBoot())
}

// The id is only compared, never shown: anything but short lower-case hex is
// read as no id.
func TestCleanPeerBoot(t *testing.T) {
	id := NewBootID()
	require.Len(t, id, MaxPeerBootLen)
	require.NotEqual(t, id, NewBootID(), "each start has its own id")
	require.Equal(t, id, CleanPeerBoot(id))
	testkit.RunTable(t, []string{"", "ABCDEF", "xyz", "0123456789abcdef0123456789abcdef0", "12 34", "ab\n"},
		func(bad string) string { return fmt.Sprintf("%q", bad) },
		func(t *testing.T, bad string) error {
			if got := CleanPeerBoot(bad); got != "" {
				return fmt.Errorf("CleanPeerBoot(%q) = %q, want no id", bad, got)
			}
			return nil
		})
}
