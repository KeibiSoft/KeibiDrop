// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

// ABOUTME: Per-connection keys: a writer mixes its own fresh salt into a key that more than
// ABOUTME: one connection can hold, so no (key, nonce) pair is ever used on two connections.

package crypto

import (
	"crypto/sha512"
	"errors"
	"fmt"
)

// ConnSaltSize is the size of the random salt one end of a connection mixes into the key it
// writes with.
const ConnSaltSize = 32

// HKDF labels of the per-connection keys. A new use takes a new label.
const (
	// LabelAcceptorWrite keys what the accepting side of a handshaken conn writes. The key it
	// starts from comes only from the dialer's seeds, so a replayed handshake can bring it back.
	LabelAcceptorWrite = "keibidrop-acceptor-write-v1"
	// LabelLaneConn keys what either side of a QUIC lane conn writes. Every conn of the lane
	// starts from the same lane key.
	LabelLaneConn = "keibidrop-lane-conn-v1"
)

// DeriveConnKey derives the key one direction of one connection is sealed with: HKDF-SHA512
// over the session key, with the writer's fresh salt as the HKDF salt, and the label and the
// writer's nonce prefix as info. A new salt for every connection gives a new key for every
// connection, so a nonce counter that starts again at 1 never meets a key it met before.
func DeriveConnKey(sessionKey, salt []byte, label string, writerPrefix uint32) ([]byte, error) {
	if len(sessionKey) != KeySize {
		return nil, fmt.Errorf("conn key: session key is %d bytes, want %d", len(sessionKey), KeySize)
	}
	if len(salt) != ConnSaltSize {
		return nil, fmt.Errorf("conn key: salt is %d bytes, want %d", len(salt), ConnSaltSize)
	}
	if label == "" {
		return nil, errors.New("conn key: empty label")
	}
	info := fmt.Sprintf("%s:%08x", label, writerPrefix)
	return deriveKeyInternalWithSalt(sha512.New, salt, info, KeySize, sessionKey)
}
