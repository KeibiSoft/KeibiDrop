// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

package crypto

import (
	"crypto/ecdh"
	"crypto/mlkem"
	"crypto/rand"
	"crypto/sha512"
	"encoding/base64"
	"errors"
	"fmt"
	"hash"
	"io"

	"golang.org/x/crypto/hkdf"
)

const seedSize = 32

func GenerateMLKEMKeypair() (*mlkem.DecapsulationKey1024, *mlkem.EncapsulationKey1024, error) {
	priv, err := mlkem.GenerateKey1024()
	if err != nil {
		return nil, nil, err
	}
	pub := priv.EncapsulationKey()
	return priv, pub, nil
}

func GenerateX25519Keypair() (*ecdh.PrivateKey, *ecdh.PublicKey, error) {
	curve := ecdh.X25519()
	priv, err := curve.GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	pub := priv.PublicKey()
	return priv, pub, nil
}

func X25519Encapsulate(seed []byte, senderPriv *ecdh.PrivateKey, recipientPub *ecdh.PublicKey) ([]byte, error) {
	if len(seed) != seedSize {
		return nil, errors.New("seed must be 32 bytes")
	}

	shared, err := senderPriv.ECDH(recipientPub)
	if err != nil {
		return nil, err
	}

	mask := make([]byte, seedSize)
	hkdfReader := hkdf.New(sha512.New, shared, nil, []byte("x25519-shared-seed-wrap"))
	if _, err := io.ReadFull(hkdfReader, mask); err != nil {
		return nil, err
	}

	ciphertext := make([]byte, seedSize)
	for i := 0; i < seedSize; i++ {
		ciphertext[i] = seed[i] ^ mask[i]
	}
	return ciphertext, nil
}

func X25519Decapsulate(ciphertext []byte, recipientPriv *ecdh.PrivateKey, senderPub *ecdh.PublicKey) ([]byte, error) {
	if len(ciphertext) != seedSize {
		return nil, errors.New("ciphertext must be 32 bytes")
	}

	shared, err := recipientPriv.ECDH(senderPub)
	if err != nil {
		return nil, err
	}

	mask := make([]byte, seedSize)
	hkdfReader := hkdf.New(sha512.New, shared, nil, []byte("x25519-shared-seed-wrap"))
	if _, err := io.ReadFull(hkdfReader, mask); err != nil {
		return nil, err
	}

	seed := make([]byte, seedSize)
	for i := range seedSize {
		seed[i] = ciphertext[i] ^ mask[i]
	}

	return seed, nil
}

func ValidateSeed(s []byte) error {
	if len(s) == 0 {
		return errors.New("shared seed must not be empty")
	}

	if len(s) < seedSize {
		return fmt.Errorf("shared seed too small: %v", len(s))
	}

	return nil
}

func deriveKeyInternal(hash func() hash.Hash, label string, size int, secrets ...[]byte) ([]byte, error) {
	total := 0
	for _, s := range secrets {
		if err := ValidateSeed(s); err != nil {
			return nil, err
		}

		total += len(s)
	}

	seed := make([]byte, total)
	offset := 0
	for _, s := range secrets {
		n := copy(seed[offset:], s)
		offset += n
	}

	hkdfStream := hkdf.New(hash, seed, nil, []byte(label))
	key := make([]byte, size)
	if _, err := io.ReadFull(hkdfStream, key); err != nil {
		return nil, err
	}
	return key, nil
}

// DeriveChaCha20Key derives a 32-byte symmetric key using SHA-512 over the given secrets.
func DeriveChaCha20Key(sharedSecrets ...[]byte) ([]byte, error) {
	return deriveKeyInternal(sha512.New, "KeibiDrop-ChaCha20-Poly1305-SEK", KeySize, sharedSecrets...)
}

// DeriveAES256Key derives a 32-byte symmetric key for AES-256-GCM.
// A different HKDF label keeps domain separation from ChaCha20 keys.
func DeriveAES256Key(sharedSecrets ...[]byte) ([]byte, error) {
	return deriveKeyInternal(sha512.New, "KeibiDrop-AES-256-GCM-SEK", KeySize, sharedSecrets...)
}

// DeriveFoldSalt derives the 32-byte session-bound fold salt from the given IKM via
// HKDF-SHA512 under a distinct label. Both peers pass the same order-normalized SEK
// material, so they derive an identical salt and agree on the fold secret.
func DeriveFoldSalt(ikm []byte) ([]byte, error) {
	return deriveKeyInternal(sha512.New, "KeibiDrop-fold-salt-v1", KeySize, ikm)
}

func Fingerprint(pub []byte) string {
	sum := sha512.Sum512(pub)
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// ProtocolFingerprintV0 computes a stable fingerprint hash of ordered public keys.
func ProtocolFingerprintV0(pubkeys map[string][]byte) (string, error) {
	// Deterministic key order
	orderedKeys := []string{"x25519", "mlkem"}

	totalLen := 0
	for _, key := range orderedKeys {
		val, ok := pubkeys[key]
		if !ok || len(val) == 0 {
			return "", errors.New("missing or empty public key: " + key)
		}
		totalLen += len(val)
	}

	concat := make([]byte, totalLen)
	offset := 0
	for _, key := range orderedKeys {
		val := pubkeys[key]
		copy(concat[offset:], val)
		offset += len(val)
	}

	sum := sha512.Sum512(concat)
	return base64.RawURLEncoding.EncodeToString(sum[:]), nil
}

type OwnKeys struct {
	MlKemPrivate *mlkem.DecapsulationKey1024
	MlKemPublic  *mlkem.EncapsulationKey1024

	X25519Private *ecdh.PrivateKey
	X25519Public  *ecdh.PublicKey
}

func (ok *OwnKeys) Validate() error {
	if ok.MlKemPrivate == nil || ok.MlKemPublic == nil || ok.X25519Private == nil || ok.X25519Public == nil {
		return fmt.Errorf("nil keys")
	}

	return nil
}

func (ok *OwnKeys) Fingerprint() (string, error) {
	if ok.MlKemPublic == nil || ok.X25519Public == nil {
		return "", fmt.Errorf("no registered pks")
	}

	pks := map[string][]byte{
		"x25519": ok.X25519Public.Bytes(),
		"mlkem":  ok.MlKemPublic.Bytes(),
	}

	return ProtocolFingerprintV0(pks)
}

func (ok *OwnKeys) ExportPubKeysAsMap() (map[string]string, error) {
	err := ok.Validate()
	if err != nil {
		return nil, err
	}

	res := map[string]string{
		"x25519": base64.RawURLEncoding.EncodeToString(ok.X25519Public.Bytes()),
		"mlkem":  base64.RawURLEncoding.EncodeToString(ok.MlKemPublic.Bytes()),
	}

	return res, nil
}

type PeerKeys struct {
	MlKemPublic  *mlkem.EncapsulationKey1024
	X25519Public *ecdh.PublicKey
}

func (pk *PeerKeys) Fingerprint() (string, error) {
	if pk.MlKemPublic == nil || pk.X25519Public == nil {
		return "", fmt.Errorf("no registered pks")
	}

	pks := map[string][]byte{
		"x25519": pk.X25519Public.Bytes(),
		"mlkem":  pk.MlKemPublic.Bytes(),
	}

	return ProtocolFingerprintV0(pks)
}

func (pk *PeerKeys) Validate() error {
	if pk.MlKemPublic == nil || pk.X25519Public == nil {
		return fmt.Errorf("nil keys")
	}

	return nil
}

func ParsePeerKeys(pubMap map[string][]byte) (*PeerKeys, error) {
	mlkemBytes, ok := pubMap["mlkem"]
	if !ok {
		return nil, errors.New("missing mlkem public key")
	}
	x25519Bytes, ok := pubMap["x25519"]
	if !ok {
		return nil, errors.New("missing x25519 public key")
	}

	mlkemPub, err := mlkem.NewEncapsulationKey1024(mlkemBytes)
	if err != nil {
		return nil, err
	}

	x25519Curve := ecdh.X25519()
	x25519Pub, err := x25519Curve.NewPublicKey(x25519Bytes)
	if err != nil {
		return nil, err
	}

	return &PeerKeys{
		MlKemPublic:  mlkemPub,
		X25519Public: x25519Pub,
	}, nil
}

// ========== IDENTITY PERSISTENCE ==========

// deriveKeyInternalWithSalt is deriveKeyInternal with a salt in HKDF-Extract.
func deriveKeyInternalWithSalt(
	hash func() hash.Hash,
	salt []byte,
	label string,
	size int,
	secrets ...[]byte,
) ([]byte, error) {
	total := 0
	for _, s := range secrets {
		if err := ValidateSeed(s); err != nil {
			return nil, err
		}
		total += len(s)
	}

	ikm := make([]byte, total)
	offset := 0
	for _, s := range secrets {
		n := copy(ikm[offset:], s)
		offset += n
	}

	hkdfStream := hkdf.New(hash, ikm, salt, []byte(label))
	key := make([]byte, size)
	if _, err := io.ReadFull(hkdfStream, key); err != nil {
		return nil, err
	}
	return key, nil
}

// DeriveFileEncryptionKey derives a 32-byte per-file AEAD key from a master key and a per-file salt via HKDF-SHA512.
// Each use case passes a distinct info string, such as "keibidrop-identity-file-v1" or "keibidrop-contacts-file-v1".
func DeriveFileEncryptionKey(masterKey, salt []byte, info string) ([]byte, error) {
	if len(masterKey) == 0 {
		return nil, errors.New("master key empty")
	}
	if len(salt) < 16 {
		return nil, errors.New("salt too short")
	}
	return deriveKeyInternalWithSalt(sha512.New, salt, info, KeySize, masterKey)
}

// ========== PRESENCE ==========

// DerivePresenceKey derives a directional presence token; the poster's fingerprint always comes first.
// The poster calls (own, peer) to POST; the checker calls (peer, own) to GET.
func DerivePresenceKey(posterFingerprint, checkerFingerprint string) ([]byte, error) {
	ikm := sha512.Sum512([]byte(posterFingerprint + ":" + checkerFingerprint))
	return deriveKeyInternal(sha512.New, "keibidrop-presence-v2", KeySize, ikm[:])
}

// ========== RELAY PRIVACY ==========

const roomPasswordSize = 32

// ExtractRoomPassword extracts the first 32 bytes from a base64-encoded fingerprint.
// Peers share this room password out-of-band; it derives the relay encryption keys.
func ExtractRoomPassword(fingerprint string) ([]byte, error) {
	decoded, err := base64.RawURLEncoding.DecodeString(fingerprint)
	if err != nil {
		return nil, fmt.Errorf("invalid fingerprint encoding: %w", err)
	}
	if len(decoded) < roomPasswordSize {
		return nil, fmt.Errorf("fingerprint too short: need %d bytes, got %d", roomPasswordSize, len(decoded))
	}
	return decoded[:roomPasswordSize], nil
}

// DeriveRelayKeys derives lookup and encryption keys from a room password (the first 32
// bytes of the shared fingerprint). lookupKey (32B) is the relay index (base64 Bearer
// token); encryptionKey (32B) encrypts registration data with ChaCha20-Poly1305.
func DeriveRelayKeys(roomPassword []byte) (lookupKey []byte, encryptionKey []byte, err error) {
	if len(roomPassword) < roomPasswordSize {
		return nil, nil, fmt.Errorf("room password must be at least %d bytes", roomPasswordSize)
	}

	// Different label ensures lookup != encryption key.
	lookupKey, err = deriveKeyInternal(sha512.New, "keibidrop-relay-lookup-v1", KeySize, roomPassword)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to derive lookup key: %w", err)
	}

	encryptionKey, err = deriveKeyInternal(sha512.New, "keibidrop-relay-encrypt-v1", KeySize, roomPassword)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to derive encryption key: %w", err)
	}

	return lookupKey, encryptionKey, nil
}

// ========== INVITES AND KNOCKS (0.6.0) ==========

// DeriveInviteKeys derives an invite's relay id and blob key from its secret
// (16 bytes for a link, 5 for a code); the relay sees only the id. Both hash a
// domain string and the secret first: the HKDF helper refuses short seeds.
func DeriveInviteKeys(secret []byte) (id, key []byte, err error) {
	if len(secret) == 0 {
		return nil, nil, errors.New("invite secret empty")
	}
	ikm := sha512.Sum512(append([]byte("keibidrop-invite-secret-v1:"), secret...))
	id, err = deriveKeyInternal(sha512.New, "keibidrop-invite-id-v1", KeySize, ikm[:])
	if err != nil {
		return nil, nil, fmt.Errorf("derive invite id: %w", err)
	}
	key, err = deriveKeyInternal(sha512.New, "keibidrop-invite-key-v1", KeySize, ikm[:])
	if err != nil {
		return nil, nil, fmt.Errorf("derive invite key: %w", err)
	}
	return id, key, nil
}

// DeriveKnockToken derives the relay token of a knock, sender first: the sender
// posts under (own, peer), the receiver polls under (peer, own). Its label
// differs from presence, so the relay cannot pair the two tokens.
func DeriveKnockToken(senderFingerprint, receiverFingerprint string) ([]byte, error) {
	ikm := sha512.Sum512([]byte(senderFingerprint + ":" + receiverFingerprint))
	return deriveKeyInternal(sha512.New, "keibidrop-knock-v1", KeySize, ikm[:])
}

// DeriveKnockKey derives the key a knock blob is encrypted with, over the same
// sender-first input as DeriveKnockToken. A key per direction means a blob the
// relay copied into the other direction does not open.
func DeriveKnockKey(senderFingerprint, receiverFingerprint string) ([]byte, error) {
	ikm := sha512.Sum512([]byte(senderFingerprint + ":" + receiverFingerprint))
	return deriveKeyInternal(sha512.New, "keibidrop-knock-key-v1", KeySize, ikm[:])
}

// The rtc labels use the same construction over the same sender-first input in
// pkg/transport/rtc, which the browser peer imports. A new label must differ
// from every label in both places.
