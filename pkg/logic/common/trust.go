// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
//
// ABOUTME: The trust policy: who connects or sends without
// ABOUTME: a prompt, and the requests that wait for a person's accept or decline.

package common

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
)

// Request intents, as the knock carries them and the events name them.
const (
	IntentConnect = "connect"
	IntentSend    = "send"
)

// Request sources: how a request reached this device.
const (
	requestFromKnock      = "knock"       // a knock on the relay
	requestFromInvite     = "invite"      // an answer to an invite this device created
	requestFromInviteJoin = "invite-join" // an invite this device joined, waiting for Connect
	requestFromLAN        = "lan"         // a local key exchange on the LAN
)

// Policy decisions.
const (
	decideAuto   = "auto"   // act at once: a device of mine, or a friend with always accept
	decidePrompt = "prompt" // ask the person
	decideRefuse = "refuse" // blocked, or a stranger where a stranger cannot be
)

// ErrRequestDeclined ends a wait when the person declined the request.
//
//nolint:staticcheck // ST1005: user-facing sentence, shown as is.
var ErrRequestDeclined = errors.New("You declined the request.")

// ErrNoSuchRequest is returned by Accept and Decline for a code with nothing
// pending.
var ErrNoSuchRequest = errors.New("no request is waiting from that device")

// pendingRequest is one request waiting for a person. Under kd.mu.
type pendingRequest struct {
	Fingerprint string
	Name        string
	Kind        string
	Intent      string
	Source      string
	Files       *KnockFiles
	At          time.Time
	// accept and decline are closed by AcceptRequest and DeclineRequest, for
	// a caller that waits (the LAN gate, the invite join).
	accept  chan struct{}
	decline chan struct{}
	// run is what AcceptRequest does for this request once the person said
	// yes; nil for a request whose caller waits on the channel instead.
	run func() error
}

// Request is the public shape of a pending request.
type Request struct {
	Fingerprint string `json:"fingerprint"`
	Name        string `json:"name"`
	Kind        string `json:"kind,omitempty"`
	Intent      string `json:"intent"`
	Source      string `json:"source"`
	SafetyWords string `json:"safety_words"`
	// OwnSafetyWords are this device's four words: the person checks the other
	// device's words on this screen and this device's on the other.
	OwnSafetyWords string      `json:"own_safety_words,omitempty"`
	Files          *KnockFiles `json:"files,omitempty"`
	At             time.Time   `json:"at"`
}

// KnockFiles describes a send that is about to happen, inside a knock and
// inside the transfer_offer event it raises.
type KnockFiles struct {
	Count int    `json:"count"`
	Bytes int64  `json:"bytes"`
	Note  string `json:"note,omitempty"`
}

// decide applies the trust table to a request from fp: a device of mine acts at
// once; a friend prompts unless AlwaysAccept is set; a stranger prompts when
// strangersAllowed, else is refused, as is a blocked contact.
func (kd *KeibiDrop) decide(fp string, strangersAllowed bool) string {
	if kd.AddressBook != nil {
		if c := kd.AddressBook.Lookup(fp); c != nil {
			switch {
			case c.Blocked():
				return decideRefuse
			case c.Trust == identity.TrustMine, c.AlwaysAccept:
				return decideAuto
			}
			return decidePrompt
		}
	}
	if strangersAllowed {
		return decidePrompt
	}
	return decideRefuse
}

// requestRepeatQuiet: a device that asks again within this long updates its
// card without a new notification. A variable so a test can shrink it.
var requestRepeatQuiet = time.Minute

// raiseRequest records a pending request and emits connect_request or
// transfer_offer. A second request from one device replaces the first.
func (kd *KeibiDrop) raiseRequest(r *pendingRequest) {
	if r.At.IsZero() {
		r.At = time.Now()
	}
	if r.Name == "" {
		r.Name = kd.peerDisplayName(r.Fingerprint)
	}
	kd.mu.Lock()
	if kd.requests == nil {
		kd.requests = make(map[string]*pendingRequest)
	}
	if old := kd.requests[r.Fingerprint]; old != nil && old != r {
		closeOnce(old.decline)
	}
	kd.requests[r.Fingerprint] = r
	quiet := false
	if r.Intent == IntentConnect {
		if kd.requestNoted == nil {
			kd.requestNoted = make(map[string]time.Time)
		}
		last, seen := kd.requestNoted[r.Fingerprint]
		quiet = seen && time.Since(last) < requestRepeatQuiet
		if !quiet {
			kd.requestNoted[r.Fingerprint] = time.Now()
		}
	}
	kd.mu.Unlock()
	if quiet {
		kd.logger.Info("The same device asked again: its card is updated, no new notification", "method", "trust", "peer", identity.ShortCode(r.Fingerprint))
		return
	}
	kd.logger.Info("Request waiting for an answer", "method", "trust", "intent", r.Intent, "source", r.Source, "peer", identity.ShortCode(r.Fingerprint))
	if r.Intent == IntentSend && r.Files != nil {
		kd.emitEvent(fmt.Sprintf("transfer_offer:%s:%d:%d", r.Fingerprint, r.Files.Count, r.Files.Bytes))
		return
	}
	kd.emitEvent("connect_request:" + r.Fingerprint + ":" + r.Name)
}

// takeRequestIf removes r if it is still the pending request of its device: a
// newer request from the same device stays. It reports whether r was removed.
func (kd *KeibiDrop) takeRequestIf(r *pendingRequest) bool {
	kd.mu.Lock()
	defer kd.mu.Unlock()
	if kd.requests[r.Fingerprint] == r {
		delete(kd.requests, r.Fingerprint)
		return true
	}
	return false
}

// dropConnectRequest takes away the card of a friend who asked to connect, once
// the session with them is up: both had pressed Connect, and the card stayed.
func (kd *KeibiDrop) dropConnectRequest(fp string) {
	kd.mu.Lock()
	defer kd.mu.Unlock()
	if r := kd.requests[fp]; r != nil && r.run != nil && r.Intent == IntentConnect {
		delete(kd.requests, fp)
	}
}

// takeRequest removes and returns the pending request from fp, or nil.
func (kd *KeibiDrop) takeRequest(fp string) *pendingRequest {
	kd.mu.Lock()
	defer kd.mu.Unlock()
	r := kd.requests[fp]
	if r != nil {
		delete(kd.requests, fp)
	}
	return r
}

// Requests lists the requests waiting for an answer, oldest first.
func (kd *KeibiDrop) Requests() []Request {
	kd.mu.Lock()
	own := ""
	if kd.session != nil {
		own = SafetyWordsString(kd.session.OwnFingerprint)
	}
	out := make([]Request, 0, len(kd.requests))
	for _, r := range kd.requests {
		out = append(out, Request{
			Fingerprint: r.Fingerprint, Name: r.Name, Kind: r.Kind, Intent: r.Intent, Source: r.Source,
			SafetyWords: SafetyWordsString(r.Fingerprint), OwnSafetyWords: own, Files: r.Files, At: r.At,
		})
	}
	kd.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out
}

// AcceptRequest answers yes to the request from fp, or to the oldest when fp is
// empty, and runs what it asked for: a connect, a send, an invite answer or a
// LAN tap. It runs on the calling goroutine.
func (kd *KeibiDrop) AcceptRequest(fp string) error {
	fp = strings.TrimSpace(fp)
	if fp == "" {
		if reqs := kd.Requests(); len(reqs) > 0 {
			fp = reqs[0].Fingerprint
		}
	}
	if err := kd.AcceptBlocked(fp); err != nil {
		return err
	}
	r := kd.takeRequest(fp)
	if r == nil {
		return ErrNoSuchRequest
	}
	kd.logger.Info("Request accepted", "method", "trust", "intent", r.Intent, "source", r.Source, "peer", identity.ShortCode(fp))
	closeOnce(r.accept)
	if r.run != nil {
		return r.run()
	}
	return nil
}

// AcceptBlocked returns ErrConnectedElsewhere when accepting the request from
// fp would connect while a session with another peer has its link up, else
// nil. The request stays, so the person can accept it after a disconnect.
func (kd *KeibiDrop) AcceptBlocked(fp string) error {
	fp = strings.TrimSpace(fp)
	kd.mu.Lock()
	r := kd.requests[fp]
	connects := r != nil && r.run != nil
	kd.mu.Unlock()
	if connects && kd.linkUpWithOther(fp) {
		return ErrConnectedElsewhere
	}
	return nil
}

// DeclineRequest answers no to the request from fp. Nothing is sent to the
// other device; its own wait ends on its side. An empty fp declines the oldest.
func (kd *KeibiDrop) DeclineRequest(fp string) error {
	fp = strings.TrimSpace(fp)
	if fp == "" {
		if reqs := kd.Requests(); len(reqs) > 0 {
			fp = reqs[0].Fingerprint
		}
	}
	r := kd.takeRequest(fp)
	if r == nil {
		return ErrNoSuchRequest
	}
	kd.logger.Info("Request declined", "method", "trust", "intent", r.Intent, "source", r.Source, "peer", identity.ShortCode(fp))
	closeOnce(r.decline)
	return nil
}

// waitForAnswer blocks until the request is accepted, declined, or abort
// fires. It returns nil on accept.
func (kd *KeibiDrop) waitForAnswer(r *pendingRequest, abort <-chan struct{}) error {
	select {
	case <-r.accept:
		return nil
	case <-r.decline:
		return ErrRequestDeclined
	case <-abort:
		kd.takeRequest(r.Fingerprint)
		return ErrConnectCancelled
	}
}

// newPendingRequest builds a request whose caller waits on its channels.
func newPendingRequest(fp, name, kind, intent, source string) *pendingRequest {
	return &pendingRequest{
		Fingerprint: fp, Name: name, Kind: kind, Intent: intent, Source: source,
		accept: make(chan struct{}), decline: make(chan struct{}),
	}
}

// closeOnce closes c unless it is nil or closed.
func closeOnce(c chan struct{}) {
	if c == nil {
		return
	}
	select {
	case <-c:
	default:
		close(c)
	}
}
