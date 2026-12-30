// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"regexp"
	"strings"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
	"github.com/stretchr/testify/require"
)

// peerCodeN returns a peer code (86 base64url characters of 64 bytes) that
// differs per seed, for tests that save contacts: the address book refuses
// anything that is not a code since 0.6.0.
func peerCodeN(seed byte) string {
	raw := make([]byte, 64)
	for i := range raw {
		raw[i] = seed + byte(i)
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

// The list is the contract: every device shows the same four words for a
// code, on every release. A change here is a protocol change.
func TestSafetyWordsListIsStable(t *testing.T) {
	seen := make(map[string]struct{}, len(safetyWordList))
	word := regexp.MustCompile(`^[a-z]{3,7}$`)
	for i, w := range safetyWordList {
		require.Regexp(t, word, w, "word %d", i)
		_, dup := seen[w]
		require.False(t, dup, "word %d %q repeats", i, w)
		seen[w] = struct{}{}
	}
	require.Len(t, seen, 1024)
	sum := sha256.Sum256([]byte(strings.Join(safetyWordList[:], "\n") + "\n"))
	require.Equal(t, "868bb2eb862de0698f29c65675b8fce7e857b790813e8a3381ac003447b033f1", hex.EncodeToString(sum[:]),
		"the safety word list changed; every existing device would show other words")
}

func TestSafetyWords(t *testing.T) {
	// The first five bytes pick the words, ten bits each, big-endian:
	// 0000000001 0000000010 0000000011 0000000100 is the bytes
	// 0x00 0x40 0x20 0x0C 0x04, the indexes 1, 2, 3, 4.
	raw := make([]byte, 64)
	raw[0], raw[1], raw[2], raw[3], raw[4] = 0x00, 0x40, 0x20, 0x0C, 0x04
	code := base64.RawURLEncoding.EncodeToString(raw)
	words, err := SafetyWords(code)
	require.NoError(t, err)
	require.Equal(t, [4]string{safetyWordList[1], safetyWordList[2], safetyWordList[3], safetyWordList[4]}, words)
	require.Equal(t, strings.Join(words[:], " "), SafetyWordsString(code))

	// All ones: the last word of the list, four times.
	for i := range raw[:5] {
		raw[i] = 0xff
	}
	words, err = SafetyWords(" " + base64.RawURLEncoding.EncodeToString(raw) + "\n")
	require.NoError(t, err)
	require.Equal(t, [4]string{safetyWordList[1023], safetyWordList[1023], safetyWordList[1023], safetyWordList[1023]}, words)

	// Only a code has safety words.
	_, err = SafetyWords("not a code")
	require.ErrorIs(t, err, identity.ErrCodeShape)
	require.Equal(t, "", SafetyWordsString(""))

	// Two codes that differ in the first byte differ in the first word.
	a, _ := SafetyWords(peerCodeN(1))
	b, _ := SafetyWords(peerCodeN(2))
	require.NotEqual(t, a[0], b[0])
}

func TestValidateFingerprintSpeaksInSentences(t *testing.T) {
	require.ErrorIs(t, ValidateFingerprint(""), ErrEmptyFingerprint)
	require.ErrorIs(t, ValidateFingerprint("   "), ErrEmptyFingerprint)
	err := ValidateFingerprint("not-a-code")
	require.ErrorIs(t, err, identity.ErrCodeShape)
	require.True(t, strings.HasSuffix(err.Error(), "."), "a sentence: %q", err.Error())
	require.NoError(t, ValidateFingerprint(peerCodeN(3)))
	require.NoError(t, ValidateFingerprint(" "+peerCodeN(3)+"\n"), "AddPeerFingerprint trims first; the validator forgives white space too")
}

func TestNameKindAndUsage(t *testing.T) {
	kd := newBareKD()
	require.Equal(t, "", kd.Name())
	kd.DeviceKind = "Desktop"
	require.Equal(t, "desktop", kd.Kind(), "the kind is cleaned like a peer's")

	require.ErrorIs(t, kd.SetName("Laptop"), ErrNoIdentity, "no identity: nothing to write the name to")

	require.Error(t, kd.SetUsage("nonsense"))
	require.Equal(t, identity.TrustFriend, kd.DefaultTrust())
	require.NoError(t, kd.SetUsage(" Mine "))
	require.Equal(t, identity.TrustMine, kd.DefaultTrust())
	require.NoError(t, kd.SetUsage(UsageWork))
	require.Equal(t, identity.TrustFriend, kd.DefaultTrust())

	require.Error(t, kd.SetDeviceKind("toaster"))
	require.NoError(t, kd.SetDeviceKind("NAS"))
	require.Equal(t, "nas", kd.Kind())
}

func TestContactTrustAndLabel(t *testing.T) {
	kd := newBareKD()
	require.Equal(t, identity.TrustStranger, kd.contactTrust(peerCodeN(1)), "no book: everyone is a stranger")

	ab, err := identity.LoadAddressBook(t.TempDir(), nil)
	require.NoError(t, err)
	kd.AddressBook = ab
	require.NoError(t, ab.AddContact(identity.Contact{Name: "Bob", Fingerprint: peerCodeN(1), Trust: identity.TrustMine}))
	require.NoError(t, ab.AddContact(identity.Contact{Fingerprint: peerCodeN(2), TheirName: "Alice's phone"}))
	require.Equal(t, identity.TrustMine, kd.contactTrust(peerCodeN(1)))
	require.Equal(t, identity.TrustFriend, kd.contactTrust(peerCodeN(2)))
	require.Equal(t, identity.TrustStranger, kd.contactTrust(peerCodeN(3)))

	require.Equal(t, "Bob", kd.peerDisplayName(peerCodeN(1)))
	require.Equal(t, "Alice's phone", kd.peerDisplayName(peerCodeN(2)))
	require.Equal(t, SafetyWordsString(peerCodeN(3)), kd.peerDisplayName(peerCodeN(3)), "a stranger is named by its safety words")
	kd.SetPeerHint("Cosmic Waffle", "desktop")
	require.Equal(t, "Cosmic Waffle", kd.peerDisplayName(peerCodeN(3)), "a surface's hint names it")
}
