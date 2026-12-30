// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
// Protocol 0.6.0: the version, caps, name and kind fields of the relay
// registration blob, as in the handshake. They are encrypted, omitted when
// empty, and ignored by a 0.5.x reader.

package common

import (
	"encoding/json"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/stretchr/testify/require"

	"github.com/KeibiSoft/KeibiDrop/pkg/session"
)

func TestPeerRegistrationProtocolFieldsOnTheWire(t *testing.T) {
	bare, err := json.Marshal(PeerRegistration{Fingerprint: "fp", Listen: &ConnectionHint{Port: 26001}})
	require.NoError(t, err)
	for _, key := range []string{`"version"`, `"caps"`, `"name"`, `"kind"`} {
		require.NotContains(t, string(bare), key, "nothing new on the wire when nothing is set")
	}

	full := PeerRegistration{
		Fingerprint: "fp",
		Listen:      &ConnectionHint{Port: 26001},
		MixedLegs:   true,
		Version:     session.ProtocolVersion,
		Caps:        session.OwnCaps(),
		Name:        "Bob's laptop",
		Kind:        session.KindDesktop,
	}
	raw, err := json.Marshal(full)
	require.NoError(t, err)
	var back PeerRegistration
	require.NoError(t, json.Unmarshal(raw, &back))
	require.Equal(t, full.Version, back.Version)
	require.Equal(t, full.Caps, back.Caps)
	require.Equal(t, full.Name, back.Name)
	require.Equal(t, full.Kind, back.Kind)
	require.True(t, back.MixedLegs, "the older field still rides along")

	// The 0.5.1 registration struct, field for field, reads a 0.6.0 blob.
	var old struct {
		Fingerprint string            `json:"fingerprint"`
		PublicKeys  map[string]string `json:"public_keys"`
		Listen      *ConnectionHint   `json:"listen"`
		Listen4     *ConnectionHint   `json:"listen4,omitempty"`
		Reverse     *ConnectionHint   `json:"reverse,omitempty"`
		LocalAddrs  []string          `json:"local_addrs,omitempty"`
		Timestamp   int64             `json:"timestamp"`
		MixedLegs   bool              `json:"mixed_legs,omitempty"`
	}
	require.NoError(t, json.Unmarshal(raw, &old))
	require.Equal(t, 26001, old.Listen.Port)
	require.True(t, old.MixedLegs)

	// And a 0.5.1 blob reads here with the new fields at their zero values,
	// which getRoomFromRelay takes as "nothing said".
	var fromOld PeerRegistration
	require.NoError(t, json.Unmarshal(bare, &fromOld))
	require.Zero(t, fromOld.Version)
	require.Empty(t, fromOld.Caps)
	require.Empty(t, fromOld.Name)
}

// PeerProtocol reads the session's record of the peer and survives a nil
// session.
func TestPeerProtocolReadsTheSession(t *testing.T) {
	kd := &KeibiDrop{}
	v, caps, name, kind := kd.PeerProtocol()
	require.Zero(t, v)
	require.Empty(t, caps)
	require.Empty(t, name)
	require.Empty(t, kind)

	s, err := session.InitSession(testkit.DiscardLogger(), 26002, 26001)
	require.NoError(t, err)
	kd.session = s
	s.SetPeerInfo(session.ProtocolVersion, []string{session.CapNames, session.CapRTC}, " Alice's  NAS ", "NAS")
	v, caps, name, kind = kd.PeerProtocol()
	require.Equal(t, session.ProtocolVersion, v)
	require.ElementsMatch(t, []string{session.CapNames, session.CapRTC}, caps)
	require.Equal(t, "Alice's NAS", name)
	require.Equal(t, session.KindNAS, kind)
}
