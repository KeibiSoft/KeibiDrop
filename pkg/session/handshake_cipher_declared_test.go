// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
// The declared-cipher field, upstreamed from KeibiDropWeb so both repos run one
// pkg/session. An inbound flight carries the peer's outbound, encrypted with the
// one suite that peer committed; a peer that names it lets us read even a suite
// our own preference list would not have picked. A browser offers ChaCha20 only
// and must still read a desktop's AES-256-GCM; a desktop that optimistically
// pre-set AES must adopt a browser's ChaCha20 rather than derive the wrong key.
// Since 0.6.0 the field is mandatory: a flight without it comes from a build
// older than 0.5.0 and is refused with a named error.

package session

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	kbc "github.com/KeibiSoft/KeibiDrop/pkg/crypto"
)

func declaredCipherFixture(t *testing.T, declared string, preset kbc.CipherSuite) (*Session, error) {
	t.Helper()
	alice, msg := buildHandshakeFixture(t)

	bobPubKeys := make(map[string][]byte, 2)
	for k, v := range msg.PublicKeys {
		decoded, err := decodeBase64(v)
		require.NoError(t, err)
		bobPubKeys[k] = decoded
	}
	peerKeys, err := kbc.ParsePeerKeys(bobPubKeys)
	require.NoError(t, err)
	fp, err := peerKeys.Fingerprint()
	require.NoError(t, err)
	alice.ExpectedPeerFingerprint = fp
	alice.CipherSuite = preset
	msg.Cipher = declared

	conn := pipeWithMessage(t, msg)
	t.Cleanup(func() { _ = conn.Close() })
	return alice, PerformInboundHandshake(alice, conn)
}

// A declared suite is adopted, even over a locally pre-set guess.
func TestInboundAdoptsDeclaredCipher(t *testing.T) {
	alice, err := declaredCipherFixture(t, string(kbc.CipherChaCha20), kbc.CipherAES256)
	require.NoError(t, err)
	require.Equal(t, kbc.CipherChaCha20, alice.CipherSuite,
		"a peer that names its committed suite is believed; that is how a ChaCha20-only browser is read")
	version, caps, _, _ := alice.PeerInfo()
	require.Equal(t, ProtocolVersion1, version, "a declared cipher with no version field is the 0.5.0 wire")
	require.Empty(t, caps, "a 0.5.x peer advertises no capabilities")
}

// A flight with no cipher field is a build older than 0.5.0. It is refused
// with the one named error the UI shows, whatever suite was pre-set, and the
// pre-set suite is left alone: nothing was adopted.
func TestInboundRefusesUndeclaredCipher(t *testing.T) {
	t.Run("pre-set suite", func(t *testing.T) {
		alice, err := declaredCipherFixture(t, "", kbc.CipherAES256)
		require.ErrorIs(t, err, ErrPeerTooOld)
		require.Equal(t, kbc.CipherAES256, alice.CipherSuite)
	})
	t.Run("no pre-set suite", func(t *testing.T) {
		alice, err := declaredCipherFixture(t, "", "")
		require.ErrorIs(t, err, ErrPeerTooOld)
		require.Empty(t, alice.CipherSuite)
		version, _, _, _ := alice.PeerInfo()
		require.Zero(t, version, "a refused flight teaches nothing about the peer")
	})
	t.Run("the error is the sentence the UI shows", func(t *testing.T) {
		require.Contains(t, ErrPeerTooOld.Error(), "older than 0.5.0")
		require.Contains(t, ErrPeerTooOld.Error(), "ask them to update")
	})
}

// A declared suite this build cannot run is refused at the handshake: no key
// derived here would read the flight, and the old fallback to negotiation
// derived one that could not.
func TestInboundRefusesUnknownDeclaredCipher(t *testing.T) {
	alice, err := declaredCipherFixture(t, "aes-128-siv-totally-made-up", "")
	require.ErrorIs(t, err, ErrUnknownCipher)
	require.False(t, errors.Is(err, ErrPeerTooOld), "an unknown suite is not an old build")
	require.Empty(t, alice.CipherSuite)
}

// The outbound flight declares what it committed, so the other side can adopt it.
func TestOutboundDeclaresItsCommittedCipher(t *testing.T) {
	for _, suite := range kbc.SupportedCiphers() {
		msg := PeerHandshakeMessage{Cipher: string(suite)}
		require.True(t, kbc.IsKnownCipher(kbc.CipherSuite(msg.Cipher)))
	}
	// The field is omitted when empty, so a build that never sets it puts
	// nothing new on the wire.
	require.NotContains(t, mustJSON(t, PeerHandshakeMessage{}), `"cipher"`)
	require.Contains(t, mustJSON(t, PeerHandshakeMessage{Cipher: "chacha20-poly1305"}), `"cipher"`)
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}
