// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

package identity

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/internal/atomicfile"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	kbc "github.com/KeibiSoft/KeibiDrop/pkg/crypto"
	"github.com/stretchr/testify/require"
)

// newTestMasterKeySource returns a deterministic in-memory MasterKeySource
// suitable for unit tests. It always returns the same 32-byte key so tests
// are reproducible without touching the OS keychain.
func newTestMasterKeySource(_ *testing.T) MasterKeySource {
	return &stubMasterKeySource{
		key: []byte("test-master-key-32-bytes-exactly"),
	}
}

type stubMasterKeySource struct {
	key []byte
}

func (s *stubMasterKeySource) Master() ([]byte, error) { return s.key, nil }
func (s *stubMasterKeySource) Tier() Tier              { return TierFile }
func (s *stubMasterKeySource) KDFID() uint8            { return KDFFile }

// Identity create, load, save and key use

func TestCreateAndLoad(t *testing.T) {
	dir := t.TempDir()
	src := newTestMasterKeySource(t)

	testkit.Run(t, func() error {
		id := testkit.Must(LoadOrCreate(dir, src))
		require.NotEqual(t, "", id.Fingerprint, "empty fingerprint")
		require.NotNil(t, id.Keys)
		require.NoError(t, id.Keys.Validate())

		// Verify encrypted file exists.
		path := filepath.Join(dir, identityFile)
		info := testkit.Must(os.Stat(path))
		require.NotEqual(t, int64(0), info.Size(), "identity file is empty")
		return nil
	})
}

func TestFingerprintStability(t *testing.T) {
	dir := t.TempDir()
	src := newTestMasterKeySource(t)

	testkit.Run(t, func() error {
		id1 := testkit.Must(LoadOrCreate(dir, src))
		id2 := testkit.Must(LoadOrCreate(dir, src))
		require.Equal(t, id1.Fingerprint, id2.Fingerprint, "fingerprint changed across loads")
		return nil
	})
}

func TestLoadNonexistent(t *testing.T) {
	dir := t.TempDir()
	src := newTestMasterKeySource(t)

	_, err := Load(dir, src)
	require.True(t, os.IsNotExist(err), "expected os.IsNotExist, got: %v", err)
}

func TestSaveAndReload(t *testing.T) {
	dir := t.TempDir()
	src := newTestMasterKeySource(t)

	testkit.Run(t, func() error {
		id := testkit.Must(LoadOrCreate(dir, src))

		// Load explicitly.
		loaded := testkit.Must(Load(dir, src))
		require.Equal(t, id.Fingerprint, loaded.Fingerprint)

		// Verify key round-trip: the loaded keys produce the same fingerprint.
		fp := testkit.Must(loaded.Keys.Fingerprint())
		require.Equal(t, id.Fingerprint, fp)
		return nil
	})
}

func TestEncryptedFileNotPlaintext(t *testing.T) {
	dir := t.TempDir()
	src := newTestMasterKeySource(t)

	_, err := LoadOrCreate(dir, src)
	require.NoError(t, err)

	data, err := os.ReadFile(filepath.Join(dir, identityFile))
	require.NoError(t, err)

	// Encrypted data should not contain JSON markers.
	for _, marker := range []string{`"x25519_seed"`, `"mlkem_seed"`, `"created_at"`} {
		require.False(t, contains(data, []byte(marker)), "identity file contains plaintext marker %q", marker)
	}
}

func contains(data, sub []byte) bool {
	for i := 0; i <= len(data)-len(sub); i++ {
		match := true
		for j := range sub {
			if data[i+j] != sub[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func TestKeyFunctionality(t *testing.T) {
	dir := t.TempDir()
	src := newTestMasterKeySource(t)

	id, err := LoadOrCreate(dir, src)
	require.NoError(t, err)

	// Verify ML-KEM encapsulate/decapsulate round-trip.
	ss, ct := id.Keys.MlKemPublic.Encapsulate()
	ss2, err := id.Keys.MlKemPrivate.Decapsulate(ct)
	require.NoError(t, err)
	require.Equal(t, ss, ss2, "shared secret mismatch")

	// Verify X25519 ECDH.
	_, err = id.Keys.X25519Private.ECDH(id.Keys.X25519Public)
	require.NoError(t, err)
}

// Envelope / round-trip tests

func TestRoundTrip_KeychainTierStub(t *testing.T) {
	dir := t.TempDir()
	src := newTestMasterKeySource(t)

	testkit.Run(t, func() error {
		id := testkit.Must(LoadOrCreate(dir, src))
		loaded := testkit.Must(Load(dir, src))
		require.Equal(t, id.Fingerprint, loaded.Fingerprint)
		return nil
	})
}

func TestRoundTrip_FileTier(t *testing.T) {
	dir := t.TempDir()

	testkit.Run(t, func() error {
		src := testkit.Must(NewMasterKeySource(KeySourceOpts{
			ConfigDir:         dir,
			KeychainAvailable: func() bool { return false },
		}))
		id := testkit.Must(LoadOrCreate(dir, src))
		loaded := testkit.Must(Load(dir, src))
		require.Equal(t, id.Fingerprint, loaded.Fingerprint)
		return nil
	})
}

func TestEnvelopeAADBinding(t *testing.T) {
	dir := t.TempDir()
	src := newTestMasterKeySource(t)

	_, err := LoadOrCreate(dir, src)
	require.NoError(t, err)

	path := filepath.Join(dir, identityFile)
	data, err := os.ReadFile(path)
	require.NoError(t, err)

	// Flip a byte in the salt (bytes 8..23 of the 24-byte header).
	data[10] ^= 0xFF
	require.NoError(t, os.WriteFile(path, data, 0o600))

	_, err = Load(dir, src)
	require.Error(t, err, "expected error after tampering header")
}

func TestFilePermissions(t *testing.T) {
	dir := t.TempDir()
	// Ensure dir has 0750.
	require.NoError(t, os.Chmod(dir, 0o750))

	src := newTestMasterKeySource(t)
	_, err := LoadOrCreate(dir, src)
	require.NoError(t, err)

	testkit.RequirePerm(t, filepath.Join(dir, identityFile), 0o600)
}

func TestSchemaVersionForwardCompat(t *testing.T) {
	dir := t.TempDir()
	src := newTestMasterKeySource(t)

	testkit.Run(t, func() error {
		// Craft a serializedIdentity with a schema_version far in the future.
		id := testkit.Must(create())

		s := serializedIdentity{
			SchemaVersion: 99,
			X25519Seed:    id.Keys.X25519Private.Bytes(),
			MLKEMSeed:     id.Keys.MlKemPrivate.Bytes(),
			CreatedAt:     id.CreatedAt,
		}
		jsonBytes := testkit.Must(json.Marshal(&s))

		// Write it as an envelope.
		salt := testkit.Must(kbc.RandomBytes(envelopeSaltSize))
		header := EnvelopeHeader{KDFID: src.KDFID()}
		copy(header.Salt[:], salt)

		perFileKey := testkit.Must(derivePerFileKey(src, header, "keibidrop-identity-file-v1"))
		blob := testkit.Must(kbc.EncryptWithAAD(perFileKey, jsonBytes, header.AAD()))
		copy(header.Nonce[:], blob[:kbc.NonceSize])
		ctAndTag := blob[kbc.NonceSize:]

		path := filepath.Join(dir, identityFile)
		require.NoError(t, atomicfile.Write(path, MarshalEnvelope(header, ctAndTag), 0o600))

		_, err := Load(dir, src)
		require.ErrorIs(t, err, ErrIdentityNewerSchema)
		return nil
	})
}

func TestKeySubstitution_DifferentMasterKeyFails(t *testing.T) {
	dirA := t.TempDir()
	srcA := newTestMasterKeySource(t)

	_, err := LoadOrCreate(dirA, srcA)
	require.NoError(t, err)

	// Different master key, so derive a different source.
	srcB := &stubMasterKeySource{
		key: []byte("other-master-key-32-bytes-exactly"),
	}

	_, err = Load(dirA, srcB)
	require.Error(t, err, "expected error when loading with wrong master key")

	// Original file must remain in place (no auto-rename).
	_, statErr := os.Stat(filepath.Join(dirA, identityFile))
	require.False(t, os.IsNotExist(statErr), "original identity.enc must remain in place (no auto-rename)")
}

// A file sealed with a passphrase, and one without, name the mismatch.
func TestLoad_NamesAPassphraseMismatch(t *testing.T) {
	plain := newTestMasterKeySource(t)
	protected := &passphraseSource{provider: func() (string, error) { return "correct horse", nil }}
	for _, tc := range []struct {
		savedWith, openedWith MasterKeySource
		want                  error
	}{
		{protected, plain, ErrIdentityNeedsPassphrase},
		{plain, protected, ErrIdentityHasNoPassphrase},
	} {
		dir := t.TempDir()
		_, err := LoadOrCreate(dir, tc.savedWith)
		require.NoError(t, err)
		_, err = LoadOrCreate(dir, tc.openedWith)
		require.ErrorIs(t, err, tc.want)
		_, err = Load(dir, tc.savedWith)
		require.NoError(t, err, "the saved identity is untouched")
	}
}

// Schema 2: the display name and the kind

func TestIdentityV1EnvelopeReadsWithEmptyName(t *testing.T) {
	dir := t.TempDir()
	src := newTestMasterKeySource(t)
	testkit.Run(t, func() error {
		// What 0.5.x wrote: schema 1, no name, no kind.
		id := testkit.Must(create())
		s := serializedIdentity{
			SchemaVersion: 1,
			X25519Seed:    id.Keys.X25519Private.Bytes(),
			MLKEMSeed:     id.Keys.MlKemPrivate.Bytes(),
			CreatedAt:     id.CreatedAt,
		}
		jsonBytes := testkit.Must(json.Marshal(&s))
		salt := testkit.Must(kbc.RandomBytes(envelopeSaltSize))
		header := EnvelopeHeader{KDFID: src.KDFID()}
		copy(header.Salt[:], salt)
		perFileKey := testkit.Must(derivePerFileKey(src, header, "keibidrop-identity-file-v1"))
		blob := testkit.Must(kbc.EncryptWithAAD(perFileKey, jsonBytes, header.AAD()))
		copy(header.Nonce[:], blob[:kbc.NonceSize])
		path := filepath.Join(dir, identityFile)
		require.NoError(t, atomicfile.Write(path, MarshalEnvelope(header, blob[kbc.NonceSize:]), 0o600))

		loaded := testkit.Must(Load(dir, src))
		require.Equal(t, id.Fingerprint, loaded.Fingerprint, "the keys survive the schema step")
		require.Equal(t, "", loaded.Name)
		require.Equal(t, "", loaded.Kind)

		// Named and saved: both fields are there, and the version stays 1, the
		// newest one that 0.5.1 opens.
		loaded.Name = "Bob's laptop"
		loaded.Kind = "desktop"
		require.NoError(t, loaded.Save(dir, src))
		again := testkit.Must(Load(dir, src))
		require.Equal(t, id.Fingerprint, again.Fingerprint)
		require.Equal(t, "Bob's laptop", again.Name)
		require.Equal(t, "desktop", again.Kind)

		raw := testkit.Must(os.ReadFile(path))
		h, ct := testkit.Must2(ParseEnvelope(raw))
		key := testkit.Must(derivePerFileKey(src, h, "keibidrop-identity-file-v1"))
		pt := testkit.Must(kbc.DecryptWithAAD(key, append(append([]byte{}, h.Nonce[:]...), ct...), h.AAD()))
		var on map[string]any
		require.NoError(t, json.Unmarshal(pt, &on))
		require.EqualValues(t, 1, on["schema_version"])

		// A build before this one wrote version 2.
		on["schema_version"] = 2
		blob = testkit.Must(kbc.EncryptWithAAD(key, testkit.Must(json.Marshal(on)), h.AAD()))
		copy(h.Nonce[:], blob[:kbc.NonceSize])
		require.NoError(t, atomicfile.Write(path, MarshalEnvelope(h, blob[kbc.NonceSize:]), 0o600))
		require.Equal(t, "Bob's laptop", testkit.Must(Load(dir, src)).Name)
		return nil
	})
}
