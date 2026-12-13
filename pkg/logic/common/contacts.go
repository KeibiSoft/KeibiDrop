// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
//
// ABOUTME: This device's name and kind, the safety words of a code, and the
// ABOUTME: trust default a new contact gets. Additive over pkg/identity.

package common

import (
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
)

// nowFunc and zeroTime keep the block stamp in one place.
var (
	nowFunc  = time.Now
	zeroTime time.Time
)

// Usage answers of the first-run wizard. Each sets a new contact's trust: my
// own devices connect and send without a prompt; friends and work contacts get
// a prompt once per session.
const (
	UsageMine    = "mine"
	UsageFriends = "friends"
	UsageWork    = "work"
)

// ValidUsage reports whether s is one of the wizard's answers.
func ValidUsage(s string) bool {
	return s == UsageMine || s == UsageFriends || s == UsageWork
}

// ErrNoIdentity is returned by the calls that need a persistent identity
// (a name, a contact, an invite) while the engine runs incognito.
//
//nolint:staticcheck // ST1005: user-facing sentence, shown as is.
var ErrNoIdentity = errors.New("Turn incognito off first: this needs a device identity.")

// SafetyWords returns the four words of a code: its first 40 bits as four
// 10-bit indexes into safetyWordList. The words are the same on every surface
// and release; a test pins the list.
func SafetyWords(code string) ([4]string, error) {
	var words [4]string
	code = strings.TrimSpace(code)
	if err := identity.ValidateCode(code); err != nil {
		return words, err
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(code)
	if err != nil {
		return words, identity.ErrCodeShape
	}
	bits := uint64(raw[0])<<32 | uint64(raw[1])<<24 | uint64(raw[2])<<16 | uint64(raw[3])<<8 | uint64(raw[4])
	for i := range words {
		idx := (bits >> (30 - 10*uint(i))) & 0x3ff
		words[i] = safetyWordList[idx]
	}
	return words, nil
}

// SafetyWordsString is SafetyWords joined by single spaces, or "" for what is
// not a code. The form every surface shows.
func SafetyWordsString(code string) string {
	words, err := SafetyWords(code)
	if err != nil {
		return ""
	}
	return strings.Join(words[:], " ")
}

// DefaultDeviceName is the name the wizard prefills: the machine's host name
// without its domain, or "" when the OS does not say.
func DefaultDeviceName() string {
	h, err := os.Hostname()
	if err != nil {
		return ""
	}
	h, _, _ = strings.Cut(h, ".")
	return session.CleanPeerName(h)
}

// Name returns this device's display name as a friend sees it: the identity's
// name, or "" incognito or before one was set.
func (kd *KeibiDrop) Name() string {
	if kd.Incognito || kd.Identity == nil {
		return ""
	}
	return kd.Identity.Name
}

// Kind returns this device's kind as a friend sees it: the identity's kind
// when one was set, else what the surface declared (DeviceKind).
func (kd *KeibiDrop) Kind() string {
	if kd.Identity != nil && kd.Identity.Kind != "" {
		return kd.Identity.Kind
	}
	return session.CleanPeerKind(kd.DeviceKind)
}

// SetName stores the display name in the identity envelope and stamps it on
// the running session, so the next handshake and the next registration carry
// it. The name is cleaned as a peer would clean it on receipt.
func (kd *KeibiDrop) SetName(name string) error {
	if kd.Incognito || kd.Identity == nil || kd.identitySrc == nil {
		return ErrNoIdentity
	}
	kd.Identity.Name = session.CleanPeerName(name)
	if err := kd.Identity.Save(kd.identityConfig, kd.identitySrc); err != nil {
		return fmt.Errorf("save identity: %w", err)
	}
	kd.stampCurrentSession()
	return nil
}

// SetDeviceKind stores the device kind (session.Kind constants) in the
// identity envelope. A surface sets DeviceKind for the process instead when
// it has no identity to write to.
func (kd *KeibiDrop) SetDeviceKind(kind string) error {
	kind = session.CleanPeerKind(kind)
	if kind == "" {
		return fmt.Errorf("unknown device kind: use desktop, phone, nas, browser or headless")
	}
	if kd.Incognito || kd.Identity == nil || kd.identitySrc == nil {
		kd.DeviceKind = kind
		kd.stampCurrentSession()
		return nil
	}
	kd.Identity.Kind = kind
	if err := kd.Identity.Save(kd.identityConfig, kd.identitySrc); err != nil {
		return fmt.Errorf("save identity: %w", err)
	}
	kd.stampCurrentSession()
	return nil
}

// stampSession writes this device's name and kind on a new session, so every
// handshake and registration carries them. Incognito sends no name.
func (kd *KeibiDrop) stampSession(s *session.Session) {
	if s == nil {
		return
	}
	s.OwnName = kd.Name()
	s.OwnKind = kd.Kind()
	s.OwnBoot = kd.bootID
	kd.wireHandshakeCounters(s)
}

// wireHandshakeCounters gives a session the handshake counters of the friend it
// is for, kept with the contact in the address book: a recorded handshake then
// never replays, also after a restart. The friend is read at each call, since a
// pairing names it late; a friend that is not saved gets no counter and no rule.
func (kd *KeibiDrop) wireHandshakeCounters(s *session.Session) {
	ab := kd.AddressBook
	if s == nil || ab == nil {
		return
	}
	s.HSCounterOut = func() (uint64, error) { return ab.NextHandshakeCounter(s.PeerFingerprint()) }
	s.HSCounterIn = func(ctr uint64, commit bool) error {
		return ab.CheckHandshakeCounter(s.PeerFingerprint(), ctr, commit)
	}
}

// stampCurrentSession stamps the session in use, under kd.mu.
func (kd *KeibiDrop) stampCurrentSession() {
	kd.mu.Lock()
	s := kd.session
	kd.mu.Unlock()
	kd.stampSession(s)
}

// SetUsage stores the wizard's answer for the process: UsageMine gives new
// contacts TrustMine, the other two TrustFriend. The surface persists it.
func (kd *KeibiDrop) SetUsage(usage string) error {
	usage = strings.ToLower(strings.TrimSpace(usage))
	if !ValidUsage(usage) {
		return fmt.Errorf("unknown usage %q: use mine, friends or work", usage)
	}
	kd.Usage = usage
	return nil
}

// DefaultTrust is the trust level a contact saved now gets, from the usage
// answer: TrustMine for "my own devices", TrustFriend otherwise.
func (kd *KeibiDrop) DefaultTrust() string {
	if kd.Usage == UsageMine {
		return identity.TrustMine
	}
	return identity.TrustFriend
}

// SetPeerHint records what a surface knows about the device it is about to
// connect to before any handshake, such as the name from LAN discovery, so a
// connect_request can name it. Cleared when the session ends.
func (kd *KeibiDrop) SetPeerHint(name, kind string) {
	kd.mu.Lock()
	kd.peerHintName = session.CleanPeerName(name)
	kd.peerHintKind = session.CleanPeerKind(kind)
	kd.mu.Unlock()
}

// peerDisplayName returns the best name for a peer: what it said in its
// handshake or registration, else the surface's hint, else what the contact
// is saved as, else its safety words.
func (kd *KeibiDrop) peerDisplayName(fp string) string {
	kd.mu.Lock()
	s := kd.session
	hint := kd.peerHintName
	kd.mu.Unlock()
	if s != nil && s.PeerFingerprint() == fp {
		if _, _, name, _ := s.PeerInfo(); name != "" {
			return name
		}
	}
	if hint != "" {
		return hint
	}
	if kd.AddressBook != nil {
		if c := kd.AddressBook.Lookup(fp); c != nil {
			return c.Label()
		}
	}
	return SafetyWordsString(fp)
}

// contactTrust returns the trust level of a saved contact, or TrustStranger
// for a code that is not saved or is blocked.
func (kd *KeibiDrop) contactTrust(fp string) string {
	if kd.AddressBook == nil {
		return identity.TrustStranger
	}
	c := kd.AddressBook.Lookup(fp)
	if c == nil || c.Blocked() {
		return identity.TrustStranger
	}
	return c.Trust
}

// saveContact adds or updates a contact after a pairing or a handshake. A new
// one gets trust, kind and name; an existing one keeps its label and trust. The
// book is saved and presence posted at once. A contact that is the person's own
// device after the save arms auto-connect (armOwnDevice), so two own devices
// paired by an invite come back by themselves after either one restarts.
func (kd *KeibiDrop) saveContact(fp, label, theirName, kind, trust string) error {
	if kd.AddressBook == nil {
		return ErrNoIdentity
	}
	theirName = session.CleanPeerName(theirName)
	kind = session.CleanPeerKind(kind)
	if !identity.ValidTrust(trust) {
		trust = kd.DefaultTrust()
	}
	if kd.AddressBook.Lookup(fp) != nil {
		err := kd.AddressBook.Update(fp, func(c *identity.Contact) {
			// A name the person gives now (save-contact) names a device an
			// invite saved without one; before, it was dropped, and the name
			// then armed for auto-connect resolved to nothing (2026-12-13).
			if label != "" {
				c.Name = label
			}
			if theirName != "" {
				c.TheirName = theirName
			}
			if kind != "" {
				c.Kind = kind
			}
		})
		if err != nil {
			return err
		}
	} else {
		if label == "" {
			label = theirName
		}
		err := kd.AddressBook.AddContact(identity.Contact{
			Name: label, Fingerprint: fp, Trust: trust, Kind: kind, TheirName: theirName,
		})
		if err != nil {
			return err
		}
	}
	kd.AddressBook.UpdateLastSeen(fp)
	if err := kd.AddressBook.Save(); err != nil {
		return err
	}
	kd.ContactAdded()
	if c := kd.AddressBook.Lookup(fp); c != nil && c.Trust == identity.TrustMine {
		kd.armOwnDevice(fp, "Paired with an own device")
	}
	return nil
}

// armOwnDevice makes fp, one of the person's own devices, the auto-connect peer
// when no peer is chosen and no watchdog runs, and arms the watchdog. A choice
// already made is kept. why starts the warning when the arm fails.
func (kd *KeibiDrop) armOwnDevice(fp, why string) {
	if kd.AutoConnectPeer != "" || kd.AutoConnectArmed() || kd.parentCtx == nil {
		return
	}
	kd.AutoConnectPeer = fp
	if err := kd.StartAutoConnect(kd.parentCtx); err != nil {
		kd.logger.Warn(why+", but auto-connect could not be armed", "error", err)
	}
}

// SetContactTrust sets a contact's trust (TrustMine or TrustFriend). TrustMine
// arms the auto-connect watchdog for that contact when nothing else is armed.
func (kd *KeibiDrop) SetContactTrust(fp, level string) error {
	if kd.AddressBook == nil {
		return ErrNoIdentity
	}
	level = strings.ToLower(strings.TrimSpace(level))
	if !identity.ValidTrust(level) {
		return fmt.Errorf("unknown trust level %q: use mine or friend", level)
	}
	if err := kd.AddressBook.Update(fp, func(c *identity.Contact) { c.Trust = level }); err != nil {
		return err
	}
	if err := kd.AddressBook.Save(); err != nil {
		return err
	}
	if level == identity.TrustMine {
		kd.armOwnDevice(fp, "Trust set to mine")
	}
	return nil
}

// SetContactAlwaysAccept sets whether a friend's connects and sends skip the
// per-session prompt.
func (kd *KeibiDrop) SetContactAlwaysAccept(fp string, on bool) error {
	if kd.AddressBook == nil {
		return ErrNoIdentity
	}
	if err := kd.AddressBook.Update(fp, func(c *identity.Contact) { c.AlwaysAccept = on }); err != nil {
		return err
	}
	return kd.AddressBook.Save()
}

// SetContactBlocked blocks or unblocks a contact. A blocked contact's knocks
// and offers are dropped without an event, and no knock is sent to it.
func (kd *KeibiDrop) SetContactBlocked(fp string, blocked bool) error {
	if kd.AddressBook == nil {
		return ErrNoIdentity
	}
	err := kd.AddressBook.Update(fp, func(c *identity.Contact) {
		if blocked {
			if !c.Blocked() {
				c.BlockedAt = nowFunc()
			}
		} else {
			c.BlockedAt = zeroTime
		}
	})
	if err != nil {
		return err
	}
	return kd.AddressBook.Save()
}
