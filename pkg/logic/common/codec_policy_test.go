// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
// ABOUTME: The per-peer codec policy: from the caps the handshake
// ABOUTME: learned and the switch here, set at connect, re-derived at reconnect.

package common

import (
	"testing"

	"github.com/KeibiSoft/KeibiDrop/pkg/codec"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	"github.com/stretchr/testify/require"
)

// swapCodecSwitch sets the process switch for one test and puts the old state
// back: the default is on, and a test that leaves it off changes the next one.
func swapCodecSwitch(t *testing.T, on bool) {
	t.Helper()
	old := codec.Enabled()
	codec.SetEnabled(on)
	t.Cleanup(func() { codec.SetEnabled(old) })
}

func TestCodecPolicy_FollowsThePeerCapsAndTheSwitch(t *testing.T) {
	swapCodecSwitch(t, false)
	kd := &KeibiDrop{logger: quietLogger()}
	require.Equal(t, codec.Policy{}, kd.CodecPolicy(), "raw before any connect")
	kd.setCodecPolicy()
	require.Equal(t, codec.Policy{}, kd.CodecPolicy(), "raw with no session")

	s := &session.Session{}
	s.SetPeerInfo(session.ProtocolVersion, []string{session.CapNames, codec.CapZstd1, codec.CapZero}, "Bob's phone", session.KindPhone)
	kd.session = s
	codec.SetEnabled(false)
	kd.setCodecPolicy()
	require.Equal(t, codec.Policy{}, kd.CodecPolicy(), "the switch off here: raw, whatever Bob decodes")

	codec.SetEnabled(true)
	kd.setCodecPolicy()
	require.Equal(t, codec.Policy{Peer: codec.Set(0).With(codec.Zstd1).With(codec.Zero), Phone: true}, kd.CodecPolicy())
	st := kd.CompressionStatus()
	require.Equal(t, true, st["enabled"])
	require.Equal(t, []string{codec.CapZstd1, codec.CapZero}, st["peer_codecs"])
	require.Equal(t, true, st["peer_phone"])

	// A 0.5.x peer, or one with the switch off, advertises no codec.
	s.SetPeerInfo(session.ProtocolVersion1, nil, "", "")
	kd.setCodecPolicy()
	require.Equal(t, codec.Policy{}, kd.CodecPolicy())
}

// A reconnect re-runs the handshake, which refreshes the peer's caps; the
// policy follows them, like the lane flag follows the transport.
func TestSetModeAfterReconnect_RederivesTheCodecPolicy(t *testing.T) {
	swapCodecSwitch(t, true)
	kd := &KeibiDrop{logger: quietLogger(), ConnectionMode: "direct"}
	s := &session.Session{}
	s.SetPeerInfo(session.ProtocolVersion, []string{codec.CapZstd1}, "Alice", session.KindDesktop)
	kd.session = s
	kd.setCodecPolicy()
	require.Equal(t, codec.Policy{Peer: codec.Set(0).With(codec.Zstd1)}, kd.CodecPolicy())

	s.SetPeerInfo(session.ProtocolVersion, []string{session.CapNames}, "Alice", session.KindDesktop) // Alice restarted with the switch off
	kd.setModeAfterReconnect("")
	require.Equal(t, codec.Policy{Peer: codec.Set(0).With(codec.Zstd1)}, kd.CodecPolicy(), "no reconnect yet: nothing changes")
	kd.setModeAfterReconnect("bridge")
	require.Equal(t, codec.Policy{}, kd.CodecPolicy(), "after the reconnect the policy follows the fresh caps")

	s.SetPeerInfo(session.ProtocolVersion, []string{codec.CapZstd1, codec.CapDeflate}, "Alice", session.KindDesktop)
	kd.setModeAfterReconnect("direct")
	require.Equal(t, codec.Policy{Peer: codec.Set(0).With(codec.Zstd1).With(codec.Deflate)}, kd.CodecPolicy())
}
