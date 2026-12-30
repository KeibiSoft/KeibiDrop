// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
//
// ABOUTME: One sealed file per record kind in the identity folder, under a
// ABOUTME: per-file key from the master key source, the way the address book is kept.

package identity

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/KeibiSoft/KeibiDrop/internal/atomicfile"
	kbc "github.com/KeibiSoft/KeibiDrop/pkg/crypto"
)

// WriteSealedFile encrypts data under a per-file key derived from src and
// label, and writes it atomically to configDir/name with mode 0600. A file
// opens only under its own label, so one file never reads as another.
func WriteSealedFile(configDir, name, label string, src MasterKeySource, data []byte) error {
	if err := os.MkdirAll(configDir, 0o750); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}

	salt, err := kbc.RandomBytes(envelopeSaltSize)
	if err != nil {
		return fmt.Errorf("generate salt: %w", err)
	}

	header := EnvelopeHeader{KDFID: src.KDFID()}
	copy(header.Salt[:], salt)

	perFileKey, err := derivePerFileKey(src, header, label)
	if err != nil {
		return fmt.Errorf("derive per-file key: %w", err)
	}

	blob, err := kbc.EncryptWithAAD(perFileKey, data, header.AAD())
	if err != nil {
		return fmt.Errorf("encrypt %s: %w", name, err)
	}

	copy(header.Nonce[:], blob[:kbc.NonceSize])
	ctAndTag := blob[kbc.NonceSize:]

	path := filepath.Join(configDir, name)
	return atomicfile.Write(path, MarshalEnvelope(header, ctAndTag), 0o600)
}

// ReadSealedFile reads configDir/name, written by WriteSealedFile under the
// same label, and returns the plaintext. A missing file comes back as the
// read error itself, so os.IsNotExist tells a caller to start empty.
func ReadSealedFile(configDir, name, label string, src MasterKeySource) ([]byte, error) {
	path := filepath.Join(configDir, name)

	buf, readErr := os.ReadFile(path)
	if readErr != nil {
		if os.IsNotExist(readErr) {
			return nil, readErr
		}
		return nil, fmt.Errorf("read %s: %w", name, readErr)
	}

	if !IsV1Envelope(buf) {
		return nil, fmt.Errorf("%s: not a KDID envelope", path)
	}

	header, ctAndTag, parseErr := ParseEnvelope(buf)
	if parseErr != nil {
		return nil, fmt.Errorf("%s: %w", path, parseErr)
	}

	perFileKey, keyErr := derivePerFileKey(src, header, label)
	if keyErr != nil {
		return nil, fmt.Errorf("%s: derive key: %w", path, keyErr)
	}

	blob := make([]byte, kbc.NonceSize+len(ctAndTag))
	copy(blob[:kbc.NonceSize], header.Nonce[:])
	copy(blob[kbc.NonceSize:], ctAndTag)

	plaintext, decErr := kbc.DecryptWithAAD(perFileKey, blob, header.AAD())
	if decErr != nil {
		return nil, fmt.Errorf("%s: decrypt: %w", path, decErr)
	}
	return plaintext, nil
}
