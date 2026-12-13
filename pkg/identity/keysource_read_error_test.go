// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package identity

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	keyring "github.com/zalando/go-keyring"
)

// fakeKeychain replaces the keychain calls Master makes for one test.
func fakeKeychain(t *testing.T, get func(string) ([]byte, error), set func(string, []byte) error) {
	t.Helper()
	prevGet, prevSet := keychainGet, keychainSet
	t.Cleanup(func() { keychainGet, keychainSet = prevGet, prevSet })
	keychainGet, keychainSet = get, set
}

// A keychain that cannot be read now may still hold the key that sealed this
// device's identity. Master fails and never stores a new key over it.
func TestKeychainSource_AReadErrorNeverReplacesTheKey(t *testing.T) {
	stored := false
	fakeKeychain(t,
		func(string) ([]byte, error) {
			return nil, fmt.Errorf("keychain get: %w", errors.New("user interaction is not allowed"))
		},
		func(string, []byte) error { stored = true; return nil },
	)
	_, err := (&keychainSource{}).Master()
	require.Error(t, err, "a keychain that cannot be read fails closed")
	require.False(t, stored, "and no new key is stored over the one that may be there")
}

// A key that is really missing is created once, and read back after.
func TestKeychainSource_AMissingKeyIsCreatedOnceAndReadBack(t *testing.T) {
	var saved []byte
	fakeKeychain(t,
		func(string) ([]byte, error) {
			if saved == nil {
				return nil, fmt.Errorf("keychain get: %w", keyring.ErrNotFound)
			}
			return saved, nil
		},
		func(_ string, v []byte) error { saved = v; return nil },
	)
	k1, err := (&keychainSource{}).Master()
	require.NoError(t, err)
	require.Len(t, k1, 32)
	require.Equal(t, saved, k1, "the new key is stored")
	k2, err := (&keychainSource{}).Master()
	require.NoError(t, err)
	require.Equal(t, k1, k2, "a later start reads the same key")
}
