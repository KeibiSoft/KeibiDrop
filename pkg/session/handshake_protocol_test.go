// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
// Protocol 0.6.0: the version, caps, name and kind fields of the handshake. A
// 0.5.x flight reads as version 1, a flight with them derives the same keys,
// and a peer's claims are bounded before the UI.

package session

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/stretchr/testify/require"

	kbc "github.com/KeibiSoft/KeibiDrop/pkg/crypto"
)

// protocolPair runs one real handshake, bob outbound to alice inbound, after
// tweak has set each side up, and returns both sessions.
func protocolPair(t *testing.T, tweak func(alice, bob *Session)) (alice, bob *Session) {
	t.Helper()
	logger := testkit.DiscardLogger()

	alice, err := InitSession(logger, 26002, 26001)
	require.NoError(t, err)
	bob, err = InitSession(logger, 26004, 26003)
	require.NoError(t, err)

	alicePeer, err := kbc.ParsePeerKeys(map[string][]byte{
		"x25519": alice.OwnKeys.X25519Public.Bytes(),
		"mlkem":  alice.OwnKeys.MlKemPublic.Bytes(),
	})
	require.NoError(t, err)
	bob.PeerPubKeys = alicePeer
	alice.ExpectedPeerFingerprint, err = bob.OwnKeys.Fingerprint()
	require.NoError(t, err)
	if tweak != nil {
		tweak(alice, bob)
	}

	bobEnd, aliceEnd := net.Pipe()
	t.Cleanup(func() { _ = bobEnd.Close(); _ = aliceEnd.Close() })
	outbound := testkit.Go(func() error { return PerformOutboundHandshakeOnConn(bob, bobEnd) })
	require.NoError(t, PerformInboundHandshake(alice, aliceEnd))
	require.NoError(t, outbound())
	return alice, bob
}

// The receiver learns the sender's version, caps, name and kind from the one
// flight, and the accessors answer from them.
func TestHandshakeCarriesVersionCapsNameKind(t *testing.T) {
	alice, _ := protocolPair(t, func(_, bob *Session) {
		bob.OwnName = "  Bob's\tlaptop  "
		bob.OwnKind = "Desktop"
	})

	version, caps, name, kind := alice.PeerInfo()
	require.Equal(t, ProtocolVersion, version)
	require.Contains(t, caps, CapNames, "every 0.6.0 build sends and reads names")
	require.Equal(t, "Bob's laptop", name, "cleaned on receipt")
	require.Equal(t, KindDesktop, kind, "kinds are lower-cased")
	require.True(t, alice.PeerHas(CapNames))
	require.False(t, alice.PeerHas(CapRTC), "a cap not advertised is not there")
	require.False(t, alice.PeerHas(""), "the empty cap is never there")
}

// A sender with no name or kind puts nothing new on the wire, and the receiver
// reads empties, not placeholders.
func TestHandshakeWithoutNameOrKind(t *testing.T) {
	alice, _ := protocolPair(t, nil)
	version, _, name, kind := alice.PeerInfo()
	require.Equal(t, ProtocolVersion, version)
	require.Empty(t, name)
	require.Empty(t, kind)
}

// A kind this build does not know decodes as unknown, so a consumer never
// switches on an arbitrary word from the wire.
func TestHandshakeUnknownKindIsEmpty(t *testing.T) {
	alice, _ := protocolPair(t, func(_, bob *Session) { bob.OwnKind = "toaster" })
	_, _, _, kind := alice.PeerInfo()
	require.Empty(t, kind)
}

// The new fields are not bound into the key, which keeps a 0.6.0 peer readable
// by 0.5.x. The same fixture flight, bare and dressed, must give the same
// SEKInbound.
func TestHandshakeFieldsDoNotChangeTheKey(t *testing.T) {
	logger := testkit.DiscardLogger()
	alice, bare := buildHandshakeFixture(t)
	twin, err := InitSessionWithKeys(logger, alice.OwnKeys, alice.DefaultOutboundPort, alice.DefaultInboundPort)
	require.NoError(t, err)

	bobPubKeys := make(map[string][]byte, 2)
	for k, v := range bare.PublicKeys {
		decoded, err := decodeBase64(v)
		require.NoError(t, err)
		bobPubKeys[k] = decoded
	}
	peerKeys, err := kbc.ParsePeerKeys(bobPubKeys)
	require.NoError(t, err)
	fp, err := peerKeys.Fingerprint()
	require.NoError(t, err)
	alice.ExpectedPeerFingerprint = fp
	twin.ExpectedPeerFingerprint = fp

	dressed := bare
	dressed.Version = ProtocolVersion
	dressed.Caps = []string{CapNames, CapInvite1, CapRTC}
	dressed.Name = "Bob's laptop"
	dressed.Kind = KindDesktop

	bareConn := pipeWithMessage(t, bare)
	defer bareConn.Close()
	require.NoError(t, PerformInboundHandshake(alice, bareConn))
	// The dressed flight carries the same seeds, so to this process it is a replay of the
	// bare one, and the replay guard refuses it. This test is about the derivation, so it
	// clears the guard, as a restart does.
	resetReplayMemoriesForTest()
	dressedConn := pipeWithMessage(t, dressed)
	defer dressedConn.Close()
	require.NoError(t, PerformInboundHandshake(twin, dressedConn))

	require.NotEmpty(t, alice.SEKInbound)
	require.Equal(t, alice.SEKInbound, twin.SEKInbound, "the fields must not enter the derivation")
	require.Equal(t, alice.CipherSuite, twin.CipherSuite)

	v1, caps1, _, _ := alice.PeerInfo()
	v2, caps2, name2, _ := twin.PeerInfo()
	require.Equal(t, ProtocolVersion1, v1, "bare flight: the 0.5.x wire")
	require.Empty(t, caps1)
	require.Equal(t, ProtocolVersion, v2)
	require.ElementsMatch(t, dressed.Caps, caps2)
	require.Equal(t, "Bob's laptop", name2)
}

// A flight from a newer protocol than this build knows is read, not refused:
// the fields this build knows are taken and the rest is ignored.
func TestHandshakeAcceptsANewerVersion(t *testing.T) {
	alice, msg := buildHandshakeFixture(t)
	bobPubKeys := make(map[string][]byte, 2)
	for k, v := range msg.PublicKeys {
		decoded, err := decodeBase64(v)
		require.NoError(t, err)
		bobPubKeys[k] = decoded
	}
	peerKeys, err := kbc.ParsePeerKeys(bobPubKeys)
	require.NoError(t, err)
	alice.ExpectedPeerFingerprint, err = peerKeys.Fingerprint()
	require.NoError(t, err)

	// A version 3 flight with a field nobody here knows.
	raw, err := json.Marshal(msg)
	require.NoError(t, err)
	var loose map[string]any
	require.NoError(t, json.Unmarshal(raw, &loose))
	loose["version"] = ProtocolVersion + 1
	loose["caps"] = []string{CapNames, "teleport9"}
	loose["something_new"] = map[string]any{"x": 1}
	payload, err := json.Marshal(loose)
	require.NoError(t, err)

	server, client := net.Pipe()
	defer client.Close()
	go func() {
		defer server.Close()
		var lenBuf [4]byte
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(payload))) //nolint:gosec // G115: test payload is small
		_, _ = server.Write(lenBuf[:])
		_, _ = server.Write(payload)
	}()
	require.NoError(t, PerformInboundHandshake(alice, client))
	version, caps, _, _ := alice.PeerInfo()
	require.Equal(t, ProtocolVersion+1, version)
	require.Contains(t, caps, "teleport9", "an unknown cap is kept for a consumer that knows it")
	require.True(t, alice.PeerHas(CapNames))
}

// The wire form: nothing new is sent when nothing is set, and a struct shaped
// like the 0.5.1 message (no such fields) decodes a 0.6.0 flight without error,
// which is the tolerance the compat window rests on.
func TestHandshakeProtocolFieldsOnTheWire(t *testing.T) {
	bare := mustJSON(t, PeerHandshakeMessage{})
	for _, key := range []string{`"version"`, `"caps"`, `"name"`, `"kind"`} {
		require.NotContains(t, bare, key)
	}
	full := mustJSON(t, PeerHandshakeMessage{Cipher: "chacha20-poly1305", Version: ProtocolVersion, Caps: []string{CapNames}, Name: "n", Kind: KindNAS})
	for _, key := range []string{`"version":2`, `"caps":["names"]`, `"name":"n"`, `"kind":"nas"`} {
		require.Contains(t, full, key)
	}

	// The 0.5.1 message, field for field, as that build compiled it.
	var old struct {
		Fingerprint      string            `json:"fingerprint"`
		PublicKeys       map[string]string `json:"public_keys"`
		EncSeeds         map[string]string `json:"enc_seeds"`
		OutboundPort     int               `json:"port"`
		SupportedCiphers []string          `json:"supported_ciphers"`
		Cipher           string            `json:"cipher,omitempty"`
		Persistent       bool              `json:"persistent,omitempty"`
		KeyUpdate        bool              `json:"key_update,omitempty"`
		InboundBlocked   bool              `json:"inbound_blocked,omitempty"`
		MixedLegs        bool              `json:"mixed_legs,omitempty"`
	}
	require.NoError(t, json.Unmarshal([]byte(full), &old))
	require.Equal(t, "chacha20-poly1305", old.Cipher, "the 0.5.1 shape reads what it knows and drops the rest")
}

func TestCleanPeerName(t *testing.T) {
	long := strings.Repeat("é", MaxPeerNameLen+20)
	type nameCase struct{ in, want string }
	cases := []nameCase{
		{"", ""},
		{"   ", ""},
		{"Bob's laptop", "Bob's laptop"},
		{"  Bob's   laptop  ", "Bob's laptop"},
		{"a\x00b\x1bc\u200bd", "abc\u200bd"}, // controls go; a zero-width space is a format character, not a control
		{"line\nbreak\ttab", "line break tab"},
		{long, strings.Repeat("é", MaxPeerNameLen)},
		{strings.Repeat("a ", 60), strings.Repeat("a ", 31) + "a"},
	}
	testkit.RunTable(t, cases, func(c nameCase) string { return fmt.Sprintf("%q", c.in) },
		func(t *testing.T, c nameCase) error {
			got := CleanPeerName(c.in)
			require.Equal(t, c.want, got, "%q", c.in)
			require.LessOrEqual(t, len([]rune(got)), MaxPeerNameLen)
			return nil
		})
}

func TestCleanPeerKind(t *testing.T) {
	require.Equal(t, KindDesktop, CleanPeerKind("Desktop"))
	require.Equal(t, KindNAS, CleanPeerKind(" nas "))
	require.Equal(t, KindBrowser, CleanPeerKind("browser"))
	require.Equal(t, "", CleanPeerKind("toaster"))
	require.Equal(t, "", CleanPeerKind(""))
}

// The caps list is bounded on receipt: count, length, duplicates, empties.
func TestPeerCapsAreBounded(t *testing.T) {
	s := &Session{}
	var many []string
	for i := range maxPeerCaps + 10 {
		many = append(many, "cap"+strings.Repeat("x", i%3)+string(rune('a'+i%26))+string(rune('a'+i/26)))
	}
	many = append(many, "", "  ", strings.Repeat("y", maxCapLen+1), CapNames, CapNames)
	s.SetPeerInfo(ProtocolVersion, many, "", "")
	_, caps, _, _ := s.PeerInfo()
	require.LessOrEqual(t, len(caps), maxPeerCaps)
	seen := map[string]bool{}
	for _, c := range caps {
		require.NotEmpty(t, c)
		require.LessOrEqual(t, len(c), maxCapLen)
		require.False(t, seen[c], "duplicate %q", c)
		seen[c] = true
	}
	require.NotContains(t, caps, strings.Repeat("y", maxCapLen+1))

	// PeerInfo hands out a copy: a caller cannot edit the session's list.
	if len(caps) > 0 {
		caps[0] = "edited"
		_, again, _, _ := s.PeerInfo()
		require.NotEqual(t, "edited", again[0])
	}
}

// What this build advertises always includes names, is sorted, and a repeated
// AdvertiseCap adds nothing twice.
func TestOwnCaps(t *testing.T) {
	caps := OwnCaps()
	require.Contains(t, caps, CapNames)
	require.True(t, sortedStrings(caps))
	before := len(caps)
	AdvertiseCap(CapNames)
	AdvertiseCap("  ")
	require.Len(t, OwnCaps(), before)
}

func sortedStrings(s []string) bool {
	for i := 1; i < len(s); i++ {
		if s[i-1] > s[i] {
			return false
		}
	}
	return true
}
