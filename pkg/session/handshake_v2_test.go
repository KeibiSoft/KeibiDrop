// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: Version 2 of the handshake: one-time X25519 keys per wrap, the message
// ABOUTME: bound into the keys, sent only to a friend that takes it.

package session

import (
	"encoding/binary"
	"encoding/json"
	"net"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	kbc "github.com/KeibiSoft/KeibiDrop/pkg/crypto"
)

// v2Pair is legTestPair with bob knowing alice takes version 2, as her
// registration or an earlier handshake tells him.
func v2Pair(t *testing.T) (alice, bob *Session) {
	t.Helper()
	resetReplayMemoriesForTest()
	t.Cleanup(resetReplayMemoriesForTest)
	alice, bob = legTestPair(t)
	bob.SetPeerInfo(ProtocolVersion, OwnCaps(), "", "")
	return alice, bob
}

func wireMessage(t *testing.T, wire []byte) PeerHandshakeMessage {
	t.Helper()
	n := binary.BigEndian.Uint32(wire[:lengthHeaderSize])
	var msg PeerHandshakeMessage
	require.NoError(t, json.Unmarshal(wire[lengthHeaderSize:lengthHeaderSize+n], &msg))
	return msg
}

func wrapOf(t *testing.T, msg PeerHandshakeMessage, field string) []byte {
	t.Helper()
	b, err := decodeBase64(msg.EncSeeds[field])
	require.NoError(t, err)
	return b
}

// Both ends of a version-2 handshake derive the same keys, TCP and QUIC, and a
// frame opens across them.
func TestHandshakeV2_BothEndsDeriveTheSameKeys(t *testing.T) {
	alice, bob := v2Pair(t)
	c1, c2 := net.Pipe()
	t.Cleanup(func() { _ = c1.Close(); _ = c2.Close() })
	join := testkit.Go(func() error { return PerformOutboundHandshakeOnConn(bob, c1) })
	require.NoError(t, PerformInboundHandshake(alice, c2))
	require.NoError(t, join())

	require.NotEmpty(t, bob.SEKOutbound)
	require.Equal(t, bob.SEKOutbound, alice.SEKInbound)
	require.NotEmpty(t, bob.SEKOutboundQUIC)
	require.Equal(t, bob.SEKOutboundQUIC, alice.SEKInboundQUIC)
	require.NotEqual(t, bob.SEKOutbound, bob.SEKOutboundQUIC)
	_, bobOut := bob.BothConns()
	exchange(t, bobOut, alice.InboundConn(), 1, newRNG(t))

	msg := wireMessage(t, recordHandshake(t, bob))
	require.Equal(t, HandshakeV2, msg.HS)
	tcp, quic := wrapOf(t, msg, "x25519"), wrapOf(t, msg, "x25519_quic")
	require.Len(t, tcp, kbc.WrappedSeedSize)
	require.Len(t, quic, kbc.WrappedSeedSize)
	require.NotEqual(t, tcp[:32], quic[:32], "each wrap has its own one-time key")
}

// A friend not known to take version 2 gets version 1, which every build since
// 0.5.0 reads.
func TestHandshakeV2_OnlyToAFriendThatTakesIt(t *testing.T) {
	resetReplayMemoriesForTest()
	alice, bob := legTestPair(t)
	msg := wireMessage(t, recordHandshake(t, bob))
	require.Zero(t, msg.HS)
	require.Len(t, wrapOf(t, msg, "x25519"), 32)
	_, _, err := deliverHandshake(t, alice, recordHandshake(t, bob))
	require.NoError(t, err)
}

// In version 2 every field is bound: a field changed on the way gives the
// acceptor a key the dialer does not have, so the session fails closed at the
// first frame. In version 1 the same edits keep the key
// (TestHandshakeFieldsDoNotChangeTheKey).
func TestHandshakeV2_EveryFieldIsBound(t *testing.T) {
	edits := []struct {
		name string
		edit func(*PeerHandshakeMessage)
	}{
		{"name", func(m *PeerHandshakeMessage) { m.Name = "Mallory" }},
		{"kind", func(m *PeerHandshakeMessage) { m.Kind = KindPhone }},
		{"a cap stripped", func(m *PeerHandshakeMessage) { m.Caps = withoutCap(m.Caps, CapSalt1) }},
		{"a cap added", func(m *PeerHandshakeMessage) { m.Caps = append(m.Caps, "zz-new") }},
		{"port", func(m *PeerHandshakeMessage) { m.OutboundPort++ }},
		{"persistent", func(m *PeerHandshakeMessage) { m.Persistent = !m.Persistent }},
		{"inbound blocked", func(m *PeerHandshakeMessage) { m.InboundBlocked = !m.InboundBlocked }},
		{"reverse leg", func(m *PeerHandshakeMessage) { m.ReverseLeg = !m.ReverseLeg }},
		{"boot", func(m *PeerHandshakeMessage) { m.Boot = "00112233445566778899aabbccddeeff" }},
		{"version", func(m *PeerHandshakeMessage) { m.Version = ProtocolVersion1 }},
		{"offered ciphers", func(m *PeerHandshakeMessage) { m.SupportedCiphers = m.SupportedCiphers[:1] }},
	}
	for _, e := range edits {
		t.Run(e.name, func(t *testing.T) {
			alice, bob := v2Pair(t)
			wire := recordHandshake(t, bob)
			_, _, err := deliverHandshake(t, alice, editHandshake(t, wire, e.edit))
			if err != nil {
				return // refused outright (a stripped cap of a pinned friend): also closed
			}
			require.NotEqual(t, bob.SEKOutbound, alice.SEKInbound, "the edit kept the key")
			require.NotEqual(t, bob.SEKOutboundQUIC, alice.SEKInboundQUIC, "the edit kept the QUIC key")
		})
	}
	t.Run("no edit", func(t *testing.T) {
		alice, bob := v2Pair(t)
		_, _, err := deliverHandshake(t, alice, recordHandshake(t, bob))
		require.NoError(t, err)
		require.Equal(t, bob.SEKOutbound, alice.SEKInbound)
	})
}

// A version-2 message cannot pass as version 1: dropping the version leaves wraps
// version 1 cannot open, and swapping in version-1 sized wraps gives a key the
// dialer does not have. An attacker without an identity key makes no wrap that
// opens to the dialer's seed.
func TestHandshakeV2_CannotBeTurnedIntoVersion1(t *testing.T) {
	alice, bob := v2Pair(t)
	wire := recordHandshake(t, bob)
	_, _, err := deliverHandshake(t, alice, editHandshake(t, wire, func(m *PeerHandshakeMessage) { m.HS = 0 }))
	require.Error(t, err, "version-2 wraps opened as version 1")

	alice, bob = v2Pair(t)
	wire = recordHandshake(t, bob)
	_, _, err = deliverHandshake(t, alice, editHandshake(t, wire, func(m *PeerHandshakeMessage) {
		m.HS = 0
		for _, f := range []string{"x25519", "x25519_quic"} {
			b, derr := decodeBase64(m.EncSeeds[f])
			require.NoError(t, derr)
			m.EncSeeds[f] = encodeBase64(b[32:]) // the masked seed alone
		}
	}))
	if err == nil {
		require.NotEqual(t, bob.SEKOutbound, alice.SEKInbound, "a version-1 reading of a version-2 message found the key")
	}
}

func TestHandshakeV2_UnknownVersionIsRefused(t *testing.T) {
	alice, bob := v2Pair(t)
	wire := editHandshake(t, recordHandshake(t, bob), func(m *PeerHandshakeMessage) { m.HS = 3 })
	_, _, err := deliverHandshake(t, alice, wire)
	require.ErrorIs(t, err, ErrUnknownHandshake)
}
