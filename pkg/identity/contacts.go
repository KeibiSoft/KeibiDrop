// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.
//
// ABOUTME: Encrypted address book (contacts list) for the identity package.
// ABOUTME: Loads, saves, and manages contacts using the same envelope format as identities.

package identity

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// The address book file and the label its per-file key is derived under
// (WriteSealedFile). Both are fixed: a change would orphan every saved book.
const (
	contactsFile      = "contacts.enc"
	contactsFileLabel = "keibidrop-contacts-file-v1"
)

// Trust levels of a contact. A device of your own connects and sends without a
// prompt; a friend gets a prompt once per session unless AlwaysAccept is set; a
// stranger holds no pair token and cannot knock.
const (
	TrustMine     = "mine"
	TrustFriend   = "friend"
	TrustStranger = "stranger"
)

// ValidTrust reports whether s is a trust level a contact can hold.
func ValidTrust(s string) bool {
	return s == TrustMine || s == TrustFriend
}

// CurrentContactSchemaVersion is the schema_version this build writes; version
// 2 adds Trust, Kind, TheirName, AlwaysAccept and BlockedAt. An older contact
// reads as TrustFriend: no old file says "my own device".
const CurrentContactSchemaVersion = 2

type Contact struct {
	SchemaVersion int       `json:"schema_version,omitempty"`
	Name          string    `json:"name"`
	Fingerprint   string    `json:"fingerprint"`
	AddedAt       time.Time `json:"added_at"`
	LastSeen      time.Time `json:"last_seen,omitempty"`
	// Trust is TrustMine or TrustFriend. Kind and TheirName are what the
	// contact declared, apart from Name, the saver's label. AlwaysAccept skips
	// a friend's prompt; BlockedAt refuses its knocks and offers.
	Trust        string    `json:"trust,omitempty"`
	Kind         string    `json:"kind,omitempty"`
	TheirName    string    `json:"their_name,omitempty"`
	AlwaysAccept bool      `json:"always_accept,omitempty"`
	BlockedAt    time.Time `json:"blocked_at,omitzero"`
	// HSOut is the counter this device's next version-2 handshake to the
	// contact carries; HSIn the highest one of the contact's handshakes this
	// device confirmed. A replayed recording carries an old value and is
	// refused, also after a restart. Both only grow; a new pairing starts them
	// again.
	HSOut uint64 `json:"hs_out,omitempty"`
	HSIn  uint64 `json:"hs_in,omitempty"`
}

// ErrHandshakeCounter refuses a handshake from a contact whose counter is not
// above the last one this device confirmed: a replayed recording, or a contact
// that counts sending none.
var ErrHandshakeCounter = errors.New("handshake counter is not above the last one confirmed from this contact")

// Blocked reports whether the contact is blocked.
func (c Contact) Blocked() bool { return !c.BlockedAt.IsZero() }

// Label is what a prompt shows for the contact: the saver's label, else the
// name the contact sent, else a short form of its code.
func (c Contact) Label() string {
	switch {
	case c.Name != "":
		return c.Name
	case c.TheirName != "":
		return c.TheirName
	}
	return ShortCode(c.Fingerprint)
}

type AddressBook struct {
	mu        sync.RWMutex
	contacts  []Contact
	configDir string
	src       MasterKeySource
}

// LoadAddressBook loads the encrypted address book from configDir using src.
// It returns an empty address book when the file does not exist.
func LoadAddressBook(configDir string, src MasterKeySource) (*AddressBook, error) {
	ab := &AddressBook{configDir: configDir, src: src}

	plaintext, readErr := ReadSealedFile(configDir, contactsFile, contactsFileLabel, src)
	if readErr != nil {
		if os.IsNotExist(readErr) {
			return ab, nil // empty address book
		}
		return nil, fmt.Errorf("contacts: %w", readErr)
	}

	if jsonErr := json.Unmarshal(plaintext, &ab.contacts); jsonErr != nil {
		return nil, fmt.Errorf("contacts %s: unmarshal: %w", filepath.Join(configDir, contactsFile), jsonErr)
	}
	migrateContacts(ab.contacts)

	return ab, nil
}

// migrateContacts brings contacts read from an older file to the current
// schema in memory: a contact with no trust level is a friend. The file is
// rewritten at the next Save.
func migrateContacts(contacts []Contact) {
	for i := range contacts {
		c := &contacts[i]
		if !ValidTrust(c.Trust) {
			c.Trust = TrustFriend
		}
		if c.SchemaVersion < CurrentContactSchemaVersion {
			c.SchemaVersion = CurrentContactSchemaVersion
		}
	}
}

// Save encrypts and persists the address book to disk using the MasterKeySource
// that was provided to LoadAddressBook.
func (ab *AddressBook) Save() error {
	ab.mu.RLock()
	data, err := json.Marshal(ab.contacts)
	ab.mu.RUnlock()
	if err != nil {
		return fmt.Errorf("marshal contacts: %w", err)
	}

	return WriteSealedFile(ab.configDir, contactsFile, contactsFileLabel, ab.src, data)
}

// Add adds a contact as a friend. It returns an error when the fingerprint
// is not a peer code (ValidateCode) or already exists.
func (ab *AddressBook) Add(name, fingerprint string) error {
	return ab.AddContact(Contact{Name: name, Fingerprint: fingerprint})
}

// AddContact adds a contact with every field the caller set, after it validates
// the code. An unset trust level means a friend.
func (ab *AddressBook) AddContact(c Contact) error {
	c.Fingerprint = strings.TrimSpace(c.Fingerprint)
	if err := ValidateCode(c.Fingerprint); err != nil {
		return err
	}
	if !ValidTrust(c.Trust) {
		c.Trust = TrustFriend
	}
	c.SchemaVersion = CurrentContactSchemaVersion
	if c.AddedAt.IsZero() {
		c.AddedAt = time.Now()
	}

	ab.mu.Lock()
	defer ab.mu.Unlock()

	for _, have := range ab.contacts {
		if have.Fingerprint == c.Fingerprint {
			return fmt.Errorf("a contact with the code %s is already saved", ShortCode(c.Fingerprint))
		}
	}

	ab.contacts = append(ab.contacts, c)
	return nil
}

// Update changes one contact in place through fn, under the lock. It returns
// an error when the fingerprint is not saved. The caller saves the book.
func (ab *AddressBook) Update(fingerprint string, fn func(c *Contact)) error {
	ab.mu.Lock()
	defer ab.mu.Unlock()
	for i := range ab.contacts {
		if ab.contacts[i].Fingerprint == fingerprint {
			fn(&ab.contacts[i])
			if !ValidTrust(ab.contacts[i].Trust) {
				ab.contacts[i].Trust = TrustFriend
			}
			return nil
		}
	}
	return fmt.Errorf("contact not found")
}

// Remove removes a contact by fingerprint.
func (ab *AddressBook) Remove(fingerprint string) error {
	ab.mu.Lock()
	defer ab.mu.Unlock()

	for i, c := range ab.contacts {
		if c.Fingerprint == fingerprint {
			ab.contacts = append(ab.contacts[:i], ab.contacts[i+1:]...)
			return nil
		}
	}
	return fmt.Errorf("contact not found")
}

// Lookup returns a copy of the contact with fingerprint, or nil if not found.
// A copy: Remove shifts the slice and Update writes in place, so a pointer into
// it could show another contact's fields once the lock is dropped.
func (ab *AddressBook) Lookup(fingerprint string) *Contact {
	ab.mu.RLock()
	defer ab.mu.RUnlock()

	for i := range ab.contacts {
		if ab.contacts[i].Fingerprint == fingerprint {
			c := ab.contacts[i]
			return &c
		}
	}
	return nil
}

// NextHandshakeCounter advances the counter of this device's next handshake to
// the contact and saves it before the handshake is sent, so a crash never sends
// one value twice. It returns 0, no counter, when the fingerprint is not saved.
func (ab *AddressBook) NextHandshakeCounter(fingerprint string) (uint64, error) {
	var next uint64
	if err := ab.Update(fingerprint, func(c *Contact) { c.HSOut++; next = c.HSOut }); err != nil {
		return 0, nil // not a saved contact: no counter
	}
	if err := ab.Save(); err != nil {
		return 0, fmt.Errorf("save the handshake counter: %w", err)
	}
	return next, nil
}

// CheckHandshakeCounter accepts ctr from the contact when it is above the last
// value this device confirmed. A contact that never counted may send none (0).
// With commit it records ctr and saves: call it after the handshake's key was
// confirmed, so a forged handshake can never raise it. A fingerprint that is not
// saved has no counter rule.
func (ab *AddressBook) CheckHandshakeCounter(fingerprint string, ctr uint64, commit bool) error {
	refused, raised := false, false
	if err := ab.Update(fingerprint, func(c *Contact) {
		switch {
		case ctr == 0 && c.HSIn == 0: // neither side counts yet
		case ctr <= c.HSIn:
			refused = true
		case commit:
			c.HSIn, raised = ctr, true
		}
	}); err != nil {
		return nil // not a saved contact: no counter rule
	}
	if refused {
		return ErrHandshakeCounter
	}
	if raised {
		if err := ab.Save(); err != nil {
			return fmt.Errorf("save the handshake counter: %w", err)
		}
	}
	return nil
}

// UpdateLastSeen updates the last seen time for a contact.
func (ab *AddressBook) UpdateLastSeen(fingerprint string) {
	ab.mu.Lock()
	defer ab.mu.Unlock()

	for i := range ab.contacts {
		if ab.contacts[i].Fingerprint == fingerprint {
			ab.contacts[i].LastSeen = time.Now()
			return
		}
	}
}

// List returns a copy of all contacts.
func (ab *AddressBook) List() []Contact {
	ab.mu.RLock()
	defer ab.mu.RUnlock()

	out := make([]Contact, len(ab.contacts))
	copy(out, ab.contacts)
	return out
}

// Count returns the number of contacts.
func (ab *AddressBook) Count() int {
	ab.mu.RLock()
	defer ab.mu.RUnlock()
	return len(ab.contacts)
}

// ConfigDir returns the configDir the address book was loaded from.
func (ab *AddressBook) ConfigDir() string { return ab.configDir }
