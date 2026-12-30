// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

package identity

import (
	"encoding/base64"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/stretchr/testify/require"
)

// code returns a peer code (86 base64url characters of 64 bytes) that differs
// per seed. Add refuses anything else since 0.6.0.
func code(seed byte) string {
	raw := make([]byte, 64)
	for i := range raw {
		raw[i] = seed + byte(i)
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

// Address book add, remove, list and persistence

func TestAddAndLookup(t *testing.T) {
	dir := t.TempDir()
	src := newTestMasterKeySource(t)
	ab, err := LoadAddressBook(dir, src)
	require.NoError(t, err)
	require.NoError(t, ab.Add("Alice", code(1)))

	c := ab.Lookup(code(1))
	require.NotNil(t, c)
	require.Equal(t, "Alice", c.Name)
}

// Lookup hands out a copy: a Remove that shifts the slice, or an Update, never
// changes the contact a caller already holds (a trust decision reads it).
func TestLookup_ReturnsACopy(t *testing.T) {
	ab, err := LoadAddressBook(t.TempDir(), newTestMasterKeySource(t))
	require.NoError(t, err)
	require.NoError(t, ab.AddContact(Contact{Name: "Alice", Fingerprint: code(1), Trust: TrustFriend}))
	require.NoError(t, ab.AddContact(Contact{Name: "Bob", Fingerprint: code(2), Trust: TrustMine}))

	alice := ab.Lookup(code(1))
	require.NoError(t, ab.Remove(code(1)))
	require.Equal(t, "Alice", alice.Name, "the contact held turned into the next one in the book")
	require.Equal(t, TrustFriend, alice.Trust)

	bob := ab.Lookup(code(2))
	require.NoError(t, ab.Update(code(2), func(c *Contact) { c.Trust = TrustFriend }))
	require.Equal(t, TrustMine, bob.Trust, "a held contact changed under an Update")
	require.Equal(t, TrustFriend, ab.Lookup(code(2)).Trust, "a new Lookup sees the Update")
}

func TestAddDuplicate(t *testing.T) {
	dir := t.TempDir()
	src := newTestMasterKeySource(t)
	ab, err := LoadAddressBook(dir, src)
	require.NoError(t, err)

	require.NoError(t, ab.Add("Alice", code(1)))
	require.Error(t, ab.Add("Alice2", code(1)), "expected error on duplicate fingerprint")
}

func TestRemove(t *testing.T) {
	dir := t.TempDir()
	src := newTestMasterKeySource(t)
	ab, err := LoadAddressBook(dir, src)
	require.NoError(t, err)

	_ = ab.Add("Alice", code(1))
	_ = ab.Add("Bob", code(2))

	require.NoError(t, ab.Remove(code(1)))
	require.Nil(t, ab.Lookup(code(1)), "Alice should be removed")
	require.NotNil(t, ab.Lookup(code(2)), "Bob should still exist")
	require.Equal(t, 1, ab.Count())
}

func TestRemoveNotFound(t *testing.T) {
	dir := t.TempDir()
	src := newTestMasterKeySource(t)
	ab, err := LoadAddressBook(dir, src)
	require.NoError(t, err)

	require.Error(t, ab.Remove("nonexistent"), "expected error removing nonexistent contact")
}

func TestList(t *testing.T) {
	dir := t.TempDir()
	src := newTestMasterKeySource(t)
	ab, err := LoadAddressBook(dir, src)
	require.NoError(t, err)

	_ = ab.Add("Alice", code(1))
	_ = ab.Add("Bob", code(2))

	contacts := ab.List()
	require.Len(t, contacts, 2)

	// Verify it's a copy (mutations don't affect the address book).
	contacts[0].Name = "MUTATED"
	original := ab.Lookup(code(1))
	require.NotEqual(t, "MUTATED", original.Name, "List returned a reference, not a copy")
}

func TestPersistence(t *testing.T) {
	dir := t.TempDir()
	src := newTestMasterKeySource(t)

	testkit.Run(t, func() error {
		// Create and populate.
		ab1 := testkit.Must(LoadAddressBook(dir, src))
		_ = ab1.Add("Alice", code(1))
		_ = ab1.Add("Bob", code(2))
		require.NoError(t, ab1.Save())

		// Reload from disk.
		ab2 := testkit.Must(LoadAddressBook(dir, src))
		require.Equal(t, 2, ab2.Count())

		c := ab2.Lookup(code(1))
		require.True(t, c != nil && c.Name == "Alice", "Alice not found after reload")
		return nil
	})
}

func TestUpdateLastSeen(t *testing.T) {
	dir := t.TempDir()
	src := newTestMasterKeySource(t)
	ab, err := LoadAddressBook(dir, src)
	require.NoError(t, err)

	_ = ab.Add("Alice", code(1))

	c := ab.Lookup(code(1))
	require.True(t, c.LastSeen.IsZero(), "LastSeen should be zero initially")

	ab.UpdateLastSeen(code(1))

	c = ab.Lookup(code(1))
	require.False(t, c.LastSeen.IsZero(), "LastSeen should be set after update")
}

func TestEmptyAddressBook(t *testing.T) {
	dir := t.TempDir()
	src := newTestMasterKeySource(t)
	ab, err := LoadAddressBook(dir, src)
	require.NoError(t, err)

	require.Equal(t, 0, ab.Count())
	require.Nil(t, ab.Lookup("anything"), "Lookup should return nil on empty book")
	require.Empty(t, ab.List())
}

// Contacts v2 schema round trip

func TestContactsV2RoundTrip(t *testing.T) {
	dir := t.TempDir()
	src := newTestMasterKeySource(t)

	testkit.Run(t, func() error {
		ab := testkit.Must(LoadAddressBook(dir, src))
		_ = ab.Add("Charlie", code(3))
		require.NoError(t, ab.Save())

		ab2 := testkit.Must(LoadAddressBook(dir, src))
		c := ab2.Lookup(code(3))
		require.True(t, c != nil && c.Name == "Charlie", "contact not found after v2 round-trip")
		return nil
	})
}

// Validation on Add

func TestAddRejectsWhatIsNotACode(t *testing.T) {
	dir := t.TempDir()
	src := newTestMasterKeySource(t)
	ab, err := LoadAddressBook(dir, src)
	require.NoError(t, err)

	require.ErrorIs(t, ab.Add("Short", "fp-short"), ErrCodeShape)
	require.ErrorIs(t, ab.Add("Empty", "   "), ErrCodeEmpty)
	// 86 characters that are not base64url.
	require.ErrorIs(t, ab.Add("Junk", code(1)[:85]+"*"), ErrCodeShape)
	// The last character carries four padding bits that must be zero.
	require.ErrorIs(t, ab.Add("Tail", code(1)[:85]+"B"), ErrCodeShape)
	require.NoError(t, ab.Add("Good", " "+code(1)+"\n"), "white space around a code is trimmed")
	require.Equal(t, 1, ab.Count())

	// The duplicate check on a short code panicked before (contacts.go:134).
	err = ab.Add("Again", "fp-short")
	require.ErrorIs(t, err, ErrCodeShape)
}

func TestAddDuplicateSaysSo(t *testing.T) {
	dir := t.TempDir()
	src := newTestMasterKeySource(t)
	ab, err := LoadAddressBook(dir, src)
	require.NoError(t, err)
	require.NoError(t, ab.Add("Alice", code(1)))
	err = ab.Add("Alice again", code(1))
	require.Error(t, err)
	require.Contains(t, err.Error(), "already saved")
}

// Schema 2: trust, kind, their name, always accept, blocked

func TestContactsV1FileReadsAsFriends(t *testing.T) {
	dir := t.TempDir()
	src := newTestMasterKeySource(t)
	ab, err := LoadAddressBook(dir, src)
	require.NoError(t, err)
	// A file written by 0.5.x: no version, no trust, no kind.
	ab.contacts = []Contact{
		{Name: "Alice", Fingerprint: code(1), AddedAt: time.Now()},
		{Name: "Bob", Fingerprint: code(2), AddedAt: time.Now()},
	}
	require.NoError(t, ab.Save())

	ab2, err := LoadAddressBook(dir, src)
	require.NoError(t, err)
	for _, c := range ab2.List() {
		require.Equal(t, TrustFriend, c.Trust, "%s: an old contact is a friend", c.Name)
		require.Equal(t, CurrentContactSchemaVersion, c.SchemaVersion)
		require.False(t, c.AlwaysAccept)
		require.False(t, c.Blocked())
		require.Equal(t, c.Name, c.Label())
	}
}

func TestAddContactKeepsTheNewFields(t *testing.T) {
	dir := t.TempDir()
	src := newTestMasterKeySource(t)
	ab, err := LoadAddressBook(dir, src)
	require.NoError(t, err)
	require.NoError(t, ab.AddContact(Contact{
		Name: "Laptop", Fingerprint: code(7), Trust: TrustMine, Kind: "desktop", TheirName: "Bob's laptop",
	}))
	require.NoError(t, ab.AddContact(Contact{Fingerprint: code(8), Trust: "bogus", TheirName: "Phone"}))
	require.NoError(t, ab.Save())

	ab2, err := LoadAddressBook(dir, src)
	require.NoError(t, err)
	c := ab2.Lookup(code(7))
	require.NotNil(t, c)
	require.Equal(t, TrustMine, c.Trust)
	require.Equal(t, "desktop", c.Kind)
	require.Equal(t, "Bob's laptop", c.TheirName)
	require.Equal(t, "Laptop", c.Label())

	c = ab2.Lookup(code(8))
	require.NotNil(t, c)
	require.Equal(t, TrustFriend, c.Trust, "an unknown trust word reads as friend")
	require.Equal(t, "Phone", c.Label(), "no label typed: the name they sent")
}

func TestUpdateContact(t *testing.T) {
	dir := t.TempDir()
	src := newTestMasterKeySource(t)
	ab, err := LoadAddressBook(dir, src)
	require.NoError(t, err)
	require.NoError(t, ab.Add("Alice", code(1)))
	require.NoError(t, ab.Update(code(1), func(c *Contact) {
		c.AlwaysAccept = true
		c.BlockedAt = time.Now()
		c.Trust = "nonsense"
	}))
	c := ab.Lookup(code(1))
	require.True(t, c.AlwaysAccept)
	require.True(t, c.Blocked())
	require.Equal(t, TrustFriend, c.Trust, "Update never leaves an invalid trust")
	require.Error(t, ab.Update(code(9), func(*Contact) {}))
	require.Equal(t, code(1)[:8], ShortCode(code(1)))
	require.Equal(t, "ab", ShortCode("ab"))
}
