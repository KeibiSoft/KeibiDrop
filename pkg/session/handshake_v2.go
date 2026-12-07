// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: Version 2 of the handshake: a one-time X25519 key per seed wrap, and the
// ABOUTME: dialer's message, as sent, bound into every key derived from it.

package session

import (
	"crypto/ecdh"
	"crypto/sha512"
	"errors"
)

// HandshakeV2 is the "hs" value of a version-2 handshake message.
const HandshakeV2 = 2

// ErrUnknownHandshake refuses a handshake version this build does not know. A
// dialer sends a newer one only to a friend that advertised it.
var ErrUnknownHandshake = errors.New("unknown handshake version")

// ErrKeyNotConfirmed refuses a version-2 handshake whose dialer's first frame
// did not open under the derived key: a forged or changed handshake. Nothing of
// it reached the session.
var ErrKeyNotConfirmed = errors.New("handshake key not confirmed by the dialer's first frame")

// seedUnwrap opens one X25519 seed wrap: kbc.X25519Decapsulate for version 1,
// kbc.UnwrapSeedX25519 for version 2.
type seedUnwrap func(wrapped []byte, recipientPriv *ecdh.PrivateKey, senderPub *ecdh.PublicKey) ([]byte, error)

const transcriptLabel = "KeibiDrop-handshake-v2-transcript\x00"

// transcriptHash is SHA-512 over a label and the message bytes exactly as sent
// and as received. Every field is in those bytes: the public keys, the seed
// wraps, the caps, the ports, the name. Both ends derive their keys with it, so
// a message changed on the way gives the two ends different keys.
func transcriptHash(msg []byte) []byte {
	h := sha512.New()
	h.Write([]byte(transcriptLabel))
	h.Write(msg)
	return h.Sum(nil)
}

// handshakeBinding is what a handshake of this version adds to its key
// derivations: the transcript for version 2, nothing for version 1.
func handshakeBinding(v2 bool, msg []byte) [][]byte {
	if !v2 {
		return nil
	}
	return [][]byte{transcriptHash(msg)}
}
