// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: The version-2 X25519 seed wrap: a one-time key per wrap plus the sender's
// ABOUTME: identity key, so every wrap has its own mask (the idea of RFC 9180 Auth mode).

package crypto

import (
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha512"
	"crypto/subtle"
	"errors"
	"io"

	"golang.org/x/crypto/hkdf"
)

// WrappedSeedSize is the size of a version-2 wrap: the one-time public key, then
// the masked seed.
const WrappedSeedSize = 32 + seedSize

const seedWrapV2Label = "KeibiDrop-x25519-seed-wrap-v2"

// WrapSeedX25519 encapsulates a 32-byte seed to recipientPub. It draws a one-time
// X25519 key e and masks the seed with HKDF-SHA512 over ECDH(e, recipient) and
// ECDH(sender, recipient), bound to all three public keys. The one-time secret
// makes the mask new for every wrap, so a seed that leaks reveals no other one.
// X25519Encapsulate, the version-1 wrap, masks every seed between two devices
// with the same bytes. The identity secret authenticates the sender, as in RFC
// 9180's Auth mode; Go's crypto/hpke offers the base mode only. The result is
// the one-time public key followed by the masked seed (WrappedSeedSize bytes).
func WrapSeedX25519(seed []byte, senderPriv *ecdh.PrivateKey, recipientPub *ecdh.PublicKey) ([]byte, error) {
	if len(seed) != seedSize {
		return nil, errors.New("seed must be 32 bytes")
	}
	if senderPriv == nil || recipientPub == nil {
		return nil, errors.New("x25519 wrap: nil key")
	}
	eph, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	dhE, err := eph.ECDH(recipientPub)
	if err != nil {
		return nil, err
	}
	dhS, err := senderPriv.ECDH(recipientPub)
	if err != nil {
		return nil, err
	}
	ephPub := eph.PublicKey().Bytes()
	mask, err := seedWrapV2Mask(dhE, dhS, ephPub, senderPriv.PublicKey().Bytes(), recipientPub.Bytes())
	if err != nil {
		return nil, err
	}
	out := make([]byte, WrappedSeedSize)
	copy(out, ephPub)
	subtle.XORBytes(out[32:], seed, mask)
	return out, nil
}

// UnwrapSeedX25519 opens a WrapSeedX25519 result with the recipient's identity
// key and the sender's identity public key. A wrap made for another recipient,
// by another sender, or changed on the way opens to a different seed: the keys
// derived from it then differ, and the session fails closed.
func UnwrapSeedX25519(wrapped []byte, recipientPriv *ecdh.PrivateKey, senderPub *ecdh.PublicKey) ([]byte, error) {
	if len(wrapped) != WrappedSeedSize {
		return nil, errors.New("wrapped seed must be 64 bytes")
	}
	if recipientPriv == nil || senderPub == nil {
		return nil, errors.New("x25519 unwrap: nil key")
	}
	ephPub, err := ecdh.X25519().NewPublicKey(wrapped[:32])
	if err != nil {
		return nil, err
	}
	dhE, err := recipientPriv.ECDH(ephPub)
	if err != nil {
		return nil, err
	}
	dhS, err := recipientPriv.ECDH(senderPub)
	if err != nil {
		return nil, err
	}
	mask, err := seedWrapV2Mask(dhE, dhS, wrapped[:32], senderPub.Bytes(), recipientPriv.PublicKey().Bytes())
	if err != nil {
		return nil, err
	}
	seed := make([]byte, seedSize)
	subtle.XORBytes(seed, wrapped[32:], mask)
	return seed, nil
}

// seedWrapV2Mask derives the mask of one wrap. The info names the one-time key,
// the sender and the recipient, in that order, so a wrap cannot be replayed
// toward another recipient or turned around.
func seedWrapV2Mask(dhE, dhS, ephPub, senderPub, recipientPub []byte) ([]byte, error) {
	ikm := make([]byte, 0, len(dhE)+len(dhS))
	ikm = append(ikm, dhE...)
	ikm = append(ikm, dhS...)
	info := make([]byte, 0, len(seedWrapV2Label)+len(ephPub)+len(senderPub)+len(recipientPub))
	info = append(info, seedWrapV2Label...)
	info = append(info, ephPub...)
	info = append(info, senderPub...)
	info = append(info, recipientPub...)
	mask := make([]byte, seedSize)
	if _, err := io.ReadFull(hkdf.New(sha512.New, ikm, nil, info), mask); err != nil {
		return nil, err
	}
	return mask, nil
}
