// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

package crypto

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"sync/atomic"

	"golang.org/x/crypto/chacha20poly1305"
)

const KeySize = chacha20poly1305.KeySize
const NonceSize = chacha20poly1305.NonceSize
const EncOverhead = uint64(chacha20poly1305.NonceSize + chacha20poly1305.Overhead)

// nonceCounterBits is the width of the per-epoch message counter within the nonce. The
// packed state holds the 16-bit epoch in the high bits, the 48-bit counter in the low bits.
const nonceCounterBits = 48

// nonceCounterMask selects the 48-bit counter out of the packed state.
const nonceCounterMask = (uint64(1) << nonceCounterBits) - 1

// NonceGenerator provides deterministic per-direction AEAD nonces of the form
// [4-byte prefix][2-byte big-endian epoch][6-byte big-endian counter] = 12 bytes. The prefix
// distinguishes directions. The ratchet bumps the epoch (key generation); the 48-bit
// counter resets to 0 on each bump. Epoch and counter share one atomic word so every Next
// reads a consistent pair; the caller serializes SetEpoch against Next. At epoch 0 the layout
// is byte-identical to the old [4-byte prefix][8-byte counter] format, so a ratchet-unaware
// peer stays interoperable until the first bump.
type NonceGenerator struct {
	prefix [4]byte       // Direction/session identifier.
	state  atomic.Uint64 // (epoch << 48) | counter.
}

// NewNonceGenerator creates a nonce generator with the given prefix.
// Use different prefixes for inbound vs outbound to avoid nonce reuse.
func NewNonceGenerator(prefix uint32) *NonceGenerator {
	ng := &NonceGenerator{}
	binary.BigEndian.PutUint32(ng.prefix[:], prefix)
	return ng
}

// ErrNonceOverflow is returned by Next when the 48-bit per-epoch counter would wrap into the
// epoch bytes and reuse a (key, nonce) pair. The ratchet rotates far below 2^48 messages, so
// reaching this means rotation stalled; the caller closes that one connection.
var ErrNonceOverflow = errors.New("crypto: nonce counter overflow within an epoch (missing rekey)")

// Next returns the next nonce and advances the counter. Thread-safe. Returns ErrNonceOverflow
// if the 48-bit counter would wrap within an epoch, since a wrap carries into the epoch bytes
// and reuses a (key, nonce) pair.
func (ng *NonceGenerator) Next() ([NonceSize]byte, error) {
	// state packs epoch|counter; its big-endian uint64 is exactly [2B epoch][6B counter],
	// so one PutUint64 emits both halves.
	s := ng.state.Add(1)
	if s&nonceCounterMask == 0 {
		return [NonceSize]byte{}, ErrNonceOverflow
	}
	var nonce [NonceSize]byte
	copy(nonce[:4], ng.prefix[:])
	binary.BigEndian.PutUint64(nonce[4:], s)
	return nonce, nil
}

// SetEpoch installs a new key epoch and resets the counter, so the next Next emits
// counter 1 under that epoch. The caller must serialize SetEpoch against Next.
func (ng *NonceGenerator) SetEpoch(epoch uint16) {
	ng.state.Store(uint64(epoch) << nonceCounterBits)
}

// Count returns the current per-epoch counter (for monitoring/debugging).
func (ng *NonceGenerator) Count() uint64 {
	return ng.state.Load() & nonceCounterMask
}

// Epoch returns the current key epoch, the high 16 bits of the state (for monitoring).
func (ng *NonceGenerator) Epoch() uint16 {
	return uint16(ng.state.Load() >> nonceCounterBits)
}

// EncryptWithAAD encrypts plainText with KEK using ChaCha20-Poly1305.
// The aad is authenticated but not included in the ciphertext; pass nil for none.
// It returns [nonce | ciphertext+MAC].
func EncryptWithAAD(kek, plainText, aad []byte) ([]byte, error) {
	if len(kek) != KeySize {
		return nil, errors.New("invalid key size")
	}

	aead, err := chacha20poly1305.New(kek)
	if err != nil {
		return nil, err
	}

	nonce := make([]byte, NonceSize)
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}

	// Nonce is freshly generated above, not hardcoded.
	cipherText := aead.Seal(nil, nonce, plainText, aad) // #nosec G407

	result := make([]byte, len(nonce)+len(cipherText))
	copy(result, nonce)
	copy(result[NonceSize:], cipherText)

	return result, nil
}

// DecryptWithAAD decrypts [nonce | ciphertext+MAC] with KEK and verifies the associated data.
// The aad must match what EncryptWithAAD used, or authentication fails; pass nil when none was used.
// It returns plainText, or an error on authentication failure.
func DecryptWithAAD(kek, input, aad []byte) ([]byte, error) {
	if len(kek) != KeySize {
		return nil, errors.New("invalid key size")
	}

	if uint64(len(input)) < EncOverhead {
		return nil, errors.New("input too short")
	}

	aead, err := chacha20poly1305.New(kek)
	if err != nil {
		return nil, err
	}

	nonce := input[:chacha20poly1305.NonceSize]
	cipherText := input[chacha20poly1305.NonceSize:]

	plainText, err := aead.Open(nil, nonce, cipherText, aad)
	if err != nil {
		return nil, err
	}

	return plainText, nil
}

// Encrypt encrypts plainText using KEK with ChaCha20-Poly1305.
// Returns [nonce | ciphertext+MAC], or error.
func Encrypt(kek, plainText []byte) ([]byte, error) {
	return EncryptWithAAD(kek, plainText, nil)
}

// Decrypt decrypts [nonce | ciphertext+MAC] using KEK.
// Returns plainText or error if authentication fails.
func Decrypt(kek, input []byte) ([]byte, error) {
	return DecryptWithAAD(kek, input, nil)
}
