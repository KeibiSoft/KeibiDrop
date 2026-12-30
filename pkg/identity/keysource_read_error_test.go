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
	prevGet, prevSet, prevDelete := keychainGet, keychainSet, keychainDelete
	t.Cleanup(func() { keychainGet, keychainSet, keychainDelete = prevGet, prevSet, prevDelete })
	keychainGet, keychainSet = get, set
	keychainDelete = func(string) error { return nil }
}

// workingKeychain is a keychain in memory.
func workingKeychain(t *testing.T) (entries map[string][]byte) {
	t.Helper()
	entries = map[string][]byte{}
	fakeKeychain(t,
		func(a string) ([]byte, error) {
			if v, ok := entries[a]; ok {
				return v, nil
			}
			return nil, fmt.Errorf("keychain get: %w", keyring.ErrNotFound)
		},
		func(a string, v []byte) error { entries[a] = v; return nil },
	)
	keychainDelete = func(a string) error { delete(entries, a); return nil }
	return entries
}

// Two programs that start together, such as the app and kd, probe the keychain
// at the same time. One whose probe the other deleted took the keychain for
// missing, looked for its key in a file, and could not open its identity.
func TestIsKeychainAvailable_TwoProgramsAtOnce(t *testing.T) {
	entries := workingKeychain(t)
	set, inner := keychainSet, true
	keychainSet = func(a string, v []byte) error {
		err := set(a, v)
		if inner {
			inner = false
			require.True(t, IsKeychainAvailable(), "the other program, between this one's write and its read")
		}
		return err
	}
	require.True(t, IsKeychainAvailable())
	require.Empty(t, entries, "a probe leaves nothing")
}

// The key that sealed the saved identity opens it, whatever the keychain
// answers at this start: over SSH, or before the desktop unlocks it.
func TestNewMasterKeySource_TheSavedIdentityNamesItsKey(t *testing.T) {
	workingKeychain(t)
	for _, sealedWithKeychain := range []bool{true, false} {
		dir := t.TempDir()
		open := func(available bool) (*DeviceIdentity, Tier) {
			src, err := NewMasterKeySource(KeySourceOpts{ConfigDir: dir, KeychainAvailable: func() bool { return available }})
			require.NoError(t, err)
			id, err := LoadOrCreate(dir, src)
			require.NoError(t, err)
			return id, src.Tier()
		}
		first, tier := open(sealedWithKeychain)
		again, tierAgain := open(!sealedWithKeychain)
		require.Equal(t, tier, tierAgain)
		require.Equal(t, first.Fingerprint, again.Fingerprint)
	}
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
