// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.
//
// ABOUTME: OS keychain access for the identity master key (Tier 1a).
// ABOUTME: Wraps go-keyring with base64 encoding and an availability probe.

// keychain.go stores a per-install 32-byte master key in the OS keychain (go-keyring) for at-rest identity encryption.
// When no keychain backend is reachable, the file-master tier takes over; mobile injects KeySourceOpts.ExternalMaster instead.

package identity

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"

	keyring "github.com/zalando/go-keyring"
)

const (
	keychainService                 = "KeibiDrop"
	keychainAccountIdentityMasterV1 = "identity-master-key-v1"
)

// keychainProbeAccount starts the name of the throwaway account that
// IsKeychainAvailable writes, reads and deletes. It never touches real data.
const keychainProbeAccount = "identity-availability-probe"

// KeychainGet returns the base64-decoded bytes stored under account.
// It fails when the account is missing or the keychain is unavailable.
func KeychainGet(account string) ([]byte, error) {
	encoded, err := keyring.Get(keychainService, account)
	if err != nil {
		return nil, fmt.Errorf("keychain get %q: %w", account, err)
	}
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("keychain get %q: base64 decode: %w", account, err)
	}
	return decoded, nil
}

// keychainMissing reports whether err from KeychainGet means the entry is not
// there, as opposed to a keychain that cannot be read right now.
func keychainMissing(err error) bool { return errors.Is(err, keyring.ErrNotFound) }

// KeychainSet stores value under account in the OS keychain.
// The value is base64-encoded first because go-keyring accepts strings only.
func KeychainSet(account string, value []byte) error {
	encoded := base64.StdEncoding.EncodeToString(value)
	if err := keyring.Set(keychainService, account, encoded); err != nil {
		return fmt.Errorf("keychain set %q: %w", account, err)
	}
	return nil
}

// KeychainDelete removes the entry for account from the OS keychain.
func KeychainDelete(account string) error {
	if err := keyring.Delete(keychainService, account); err != nil {
		return fmt.Errorf("keychain delete %q: %w", account, err)
	}
	return nil
}

// IsKeychainAvailable probes the OS keychain with a set/get/delete roundtrip on a test value.
// It returns false on any error, such as no D-Bus session or an unsupported platform.
// Each probe has a name of its own: with one name, two programs that started
// together deleted each other's value, and one of them took the keychain for missing.
func IsKeychainAvailable() bool {
	account := keychainProbeAccount + "-" + rand.Text()
	if err := keychainSet(account, []byte("probe")); err != nil {
		return false
	}
	_, err := keychainGet(account)
	_ = keychainDelete(account)
	return err == nil
}
