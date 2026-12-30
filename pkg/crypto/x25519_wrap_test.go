// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package crypto

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"testing"
)

func x25519Pair(t *testing.T) (*ecdh.PrivateKey, *ecdh.PublicKey) {
	t.Helper()
	priv, pub, err := GenerateX25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	return priv, pub
}

func xorBytes(a, b []byte) []byte {
	out := make([]byte, len(a))
	for i := range a {
		out[i] = a[i] ^ b[i]
	}
	return out
}

func TestWrapSeedX25519_RoundTrip(t *testing.T) {
	aPriv, aPub := x25519Pair(t)
	bPriv, bPub := x25519Pair(t)
	seed := GenerateSeed()
	w, err := WrapSeedX25519(seed, aPriv, bPub)
	if err != nil {
		t.Fatal(err)
	}
	if len(w) != WrappedSeedSize {
		t.Fatalf("wrap is %d bytes, want %d", len(w), WrappedSeedSize)
	}
	got, err := UnwrapSeedX25519(w, bPriv, aPub)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, seed) {
		t.Fatal("unwrap returned another seed")
	}
}

// The version-1 wrap masks every seed between two devices with the same bytes:
// two wraps XOR to the two seeds XORed, so one seed that leaks gives the mask and
// with it every other seed. Each version-2 wrap has its own mask.
func TestWrapSeedX25519_EveryWrapHasItsOwnMask(t *testing.T) {
	aPriv, _ := x25519Pair(t)
	_, bPub := x25519Pair(t)
	s1, s2 := GenerateSeed(), GenerateSeed()

	v1a, err := X25519Encapsulate(s1, aPriv, bPub)
	if err != nil {
		t.Fatal(err)
	}
	v1b, err := X25519Encapsulate(s2, aPriv, bPub)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(xorBytes(v1a, v1b), xorBytes(s1, s2)) {
		t.Fatal("version 1 was expected to reuse its mask; this test no longer shows the difference")
	}

	for range 64 {
		w1, err := WrapSeedX25519(s1, aPriv, bPub)
		if err != nil {
			t.Fatal(err)
		}
		w2, err := WrapSeedX25519(s2, aPriv, bPub)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(xorBytes(w1[32:], w2[32:]), xorBytes(s1, s2)) {
			t.Fatal("two version-2 wraps share a mask")
		}
		if bytes.Equal(w1[:32], w2[:32]) {
			t.Fatal("two wraps share a one-time key")
		}
		again, err := WrapSeedX25519(s1, aPriv, bPub)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(again, w1) {
			t.Fatal("wrapping one seed twice gave the same bytes")
		}
	}
}

// A wrap opens to its seed only for its recipient, from its sender, unchanged.
func TestWrapSeedX25519_OpensOnlyAsSent(t *testing.T) {
	aPriv, aPub := x25519Pair(t)
	bPriv, bPub := x25519Pair(t)
	cPriv, cPub := x25519Pair(t)
	seed := GenerateSeed()
	w, err := WrapSeedX25519(seed, aPriv, bPub)
	if err != nil {
		t.Fatal(err)
	}
	opensTo := func(name string, wrapped []byte, priv *ecdh.PrivateKey, pub *ecdh.PublicKey) {
		t.Helper()
		got, err := UnwrapSeedX25519(wrapped, priv, pub)
		if err == nil && bytes.Equal(got, seed) {
			t.Fatalf("%s: opened to the seed", name)
		}
	}
	opensTo("another recipient", w, cPriv, aPub)
	opensTo("another claimed sender", w, bPriv, cPub)
	for _, i := range []int{0, 31, 32, 63} {
		bad := bytes.Clone(w)
		bad[i] ^= 0x01
		opensTo("a flipped byte", bad, bPriv, aPub)
	}
	// X25519 ignores the top bit of a public key (RFC 7748), so this one-time key
	// gives the same shared secret. The wrap names the key's bytes, so it still
	// opens to another seed: a wrap cannot be changed and keep its seed.
	same := bytes.Clone(w)
	same[31] ^= 0x80
	opensTo("the ignored top bit flipped", same, bPriv, aPub)
	// Turned around: the recipient's wrap back to the sender is a different wrap.
	opensTo("turned around", w, aPriv, bPub)
}

func TestWrapSeedX25519_RefusesBadInput(t *testing.T) {
	aPriv, aPub := x25519Pair(t)
	bPriv, bPub := x25519Pair(t)
	if _, err := WrapSeedX25519(make([]byte, 31), aPriv, bPub); err == nil {
		t.Fatal("a short seed was wrapped")
	}
	if _, err := UnwrapSeedX25519(make([]byte, 32), bPriv, aPub); err == nil {
		t.Fatal("a version-1 sized wrap was opened as version 2")
	}
	lowOrder := make([]byte, WrappedSeedSize) // the all-zero point has low order
	if _, err := rand.Read(lowOrder[32:]); err != nil {
		t.Fatal(err)
	}
	if _, err := UnwrapSeedX25519(lowOrder, bPriv, aPub); err == nil {
		t.Fatal("a low-order one-time key was accepted")
	}
}

// Someone who holds the sender's identity key, stolen later, computes the
// identity secret but not the one-time one, so the wraps the sender made stay
// closed to them. The version-1 wrap opens to the identity secret alone.
func TestWrapSeedX25519_TheIdentitySecretAloneDoesNotOpen(t *testing.T) {
	aPriv, aPub := x25519Pair(t)
	_, bPub := x25519Pair(t)
	seed := GenerateSeed()
	w, err := WrapSeedX25519(seed, aPriv, bPub)
	if err != nil {
		t.Fatal(err)
	}
	dhS, err := aPriv.ECDH(bPub)
	if err != nil {
		t.Fatal(err)
	}
	for _, guess := range [][]byte{make([]byte, 32), dhS} { // no one-time secret; the identity one twice
		mask, err := seedWrapV2Mask(guess, dhS, w[:32], aPub.Bytes(), bPub.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(xorBytes(w[32:], mask), seed) {
			t.Fatal("the identity secret alone opened a version-2 wrap")
		}
	}
}
