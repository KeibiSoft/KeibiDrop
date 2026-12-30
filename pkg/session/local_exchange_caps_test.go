// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package session

import (
	"io"
	"log/slog"
	"net"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
)

// The Local key exchange carries each side's caps, so the first handshake of a
// LAN pairing is version 2 too. Before, it knew no caps and fell back to
// version 1, with one X25519 mask for every seed between the two devices.
func TestLocalKeyExchange_TheFirstHandshakeIsVersion2(t *testing.T) {
	resetReplayMemoriesForTest()
	t.Cleanup(resetReplayMemoriesForTest)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	alice, err := InitSession(logger, 26032, 26031)
	require.NoError(t, err)
	bob, err := InitSession(logger, 26034, 26033)
	require.NoError(t, err)
	alice.ExpectedPeerFingerprint, bob.ExpectedPeerFingerprint = "TOFU", "TOFU"

	c1, c2 := net.Pipe()
	t.Cleanup(func() { _ = c1.Close(); _ = c2.Close() })
	join := testkit.Go(func() error { _, err := ExchangeKeysLocal(bob, c2, false); return err })
	_, err = ExchangeKeysLocal(alice, c1, true)
	require.NoError(t, err)
	require.NoError(t, join())
	require.True(t, alice.PeerHas(CapHS2), "alice learned bob's caps from the exchange")
	require.True(t, bob.PeerHas(CapHS2), "bob learned alice's caps from the exchange")

	msg := wireMessage(t, recordHandshake(t, bob))
	require.Equal(t, HandshakeV2, msg.HS, "the first handshake after a LAN exchange is version 2")
}
