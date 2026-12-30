// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
//
// ABOUTME: Knocks: a contact says "I want to connect" or "I am
// ABOUTME: sending" through the relay, and the batched poll inside the presence tick.

package common

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/KeibiSoft/KeibiDrop/pkg/crypto"
	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
)

func init() {
	session.AdvertiseCap(session.CapKnock1)
}

const (
	// knockLongPoll bounds one GET /knock; the relay holds 25 s.
	knockLongPoll = 40 * time.Second
	// knockMaxTokens is how many tokens one poll may carry (the relay's cap).
	knockMaxTokens = 64
	// knockMaxAge drops a knock the relay held longer than its own TTL, or a
	// replayed one.
	knockMaxAge = 2 * time.Minute
	// knockBlobLimit is the relay's cap on a knock body.
	knockBlobLimit = 4 << 10
)

// ErrNotAContact is returned for a knock or a send to a code that is not
// saved: a stranger holds no pair token and cannot be knocked.
//
//nolint:staticcheck // ST1005: user-facing sentence, shown as is.
var ErrNotAContact = errors.New("Save them as a contact first: a knock needs a saved contact.")

// knockBlob is the plaintext of a knock, under the knock key of its direction.
type knockBlob struct {
	Intent string      `json:"intent"`
	Name   string      `json:"name,omitempty"`
	Kind   string      `json:"kind,omitempty"`
	Files  *KnockFiles `json:"files,omitempty"`
	SentAt int64       `json:"sent_at"`
	Nonce  string      `json:"nonce"`
}

// knockErrorMapper maps the knock route's answers.
func knockErrorMapper(statusCode int, err error) error {
	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}
	switch statusCode {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge:
		return ErrInvalidPayload
	case http.StatusTooManyRequests:
		return ErrRateLimitHit
	case http.StatusServiceUnavailable:
		return ErrServerAtCapacity
	case http.StatusNotFound:
		// A relay without the route (0.5.x). Nothing to retry.
		return ErrNotFound
	default:
		return fmt.Errorf("unexpected HTTP status %d", statusCode)
	}
}

// Knock tells a saved contact through the relay that this device wants to
// connect (IntentConnect) or send (IntentSend). A device of yours connects at
// once; a friend sees a request. The knock lives 60 s on the relay.
func (kd *KeibiDrop) Knock(fp, intent string, files *KnockFiles) error {
	if kd.Incognito || kd.Identity == nil || kd.AddressBook == nil {
		return ErrNoIdentity
	}
	if kd.RelayEndoint == nil || kd.relayClient == nil {
		return fmt.Errorf("no relay configured")
	}
	if intent != IntentConnect && intent != IntentSend {
		return fmt.Errorf("unknown knock intent %q", intent)
	}
	c := kd.AddressBook.Lookup(fp)
	if c == nil || c.Blocked() {
		return ErrNotAContact
	}
	return kd.postKnock(fp, intent, files)
}

// postKnock seals one knock for fp and posts it. The busy word goes to a
// device that may not be saved here, so the contact check is Knock's.
func (kd *KeibiDrop) postKnock(fp, intent string, files *KnockFiles) error {
	if kd.Incognito || kd.Identity == nil {
		return ErrNoIdentity
	}
	if kd.RelayEndoint == nil || kd.relayClient == nil {
		return fmt.Errorf("no relay configured")
	}
	logger := kd.logger.With("method", "knock", "intent", intent, "peer", identity.ShortCode(fp))
	own := kd.Identity.Fingerprint
	token, err := crypto.DeriveKnockToken(own, fp)
	if err != nil {
		return err
	}
	key, err := crypto.DeriveKnockKey(own, fp)
	if err != nil {
		return err
	}
	nonce, err := crypto.RandomBytes(16)
	if err != nil {
		return err
	}
	plain, err := json.Marshal(knockBlob{
		Intent: intent, Name: kd.Name(), Kind: kd.Kind(), Files: files,
		SentAt: time.Now().Unix(), Nonce: base64.RawURLEncoding.EncodeToString(nonce),
	})
	if err != nil {
		return err
	}
	ct, err := crypto.Encrypt(key, plain)
	if err != nil {
		return err
	}
	blob := base64.RawURLEncoding.EncodeToString(ct)
	if len(blob) > knockBlobLimit {
		return ErrInvalidPayload
	}
	u, err := kd.relayURL("knock")
	if err != nil {
		return err
	}
	bearer := base64.RawURLEncoding.EncodeToString(token)
	resp, err := PostJSONWithURL(kd.relayClient, u, map[string]string{"Authorization": "Bearer " + bearer},
		map[string]string{"blob": blob}, knockErrorMapper)
	if resp != nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	if err != nil {
		logger.Warn("Knock not posted", "error", err)
		return err
	}
	logger.Info("Knock posted")
	return nil
}

// pollKnocks runs one GET /knock for every saved contact (up to knockMaxTokens
// tokens), holds while the relay holds, and applies the policy. ok reports an
// answer from the relay; got counts the knocks it carried.
func (kd *KeibiDrop) pollKnocks(ctx context.Context) (ok bool, got int) {
	return kd.pollKnocksFor(ctx, nil)
}

// pollKnocksFor is pollKnocks for the contacts pick takes, all for nil. The
// codes it carries are in kd.knockCarried while it runs.
func (kd *KeibiDrop) pollKnocksFor(ctx context.Context, pick func(fp string) bool) (ok bool, got int) {
	if kd.Incognito || kd.Identity == nil || kd.AddressBook == nil || kd.RelayEndoint == nil {
		return false, 0
	}
	own := kd.Identity.Fingerprint
	byToken := make(map[string]string)
	tokens := make([]string, 0, knockMaxTokens)
	for _, c := range kd.AddressBook.List() {
		if c.Blocked() || (pick != nil && !pick(c.Fingerprint)) {
			continue
		}
		if len(tokens) == knockMaxTokens {
			kd.logger.Warn("More contacts than one knock poll carries; the rest are not polled", "method", "knock-poll", "limit", knockMaxTokens)
			break
		}
		token, err := crypto.DeriveKnockToken(c.Fingerprint, own)
		if err != nil {
			continue
		}
		t := base64.RawURLEncoding.EncodeToString(token)
		byToken[t] = c.Fingerprint
		tokens = append(tokens, t)
	}
	if len(tokens) == 0 {
		return false, 0
	}
	kd.carryKnocks(byToken, 1)
	defer kd.carryKnocks(byToken, -1)
	u, err := kd.relayURL("knock")
	if err != nil {
		return false, 0
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return false, 0
	}
	req.Header.Set("Authorization", "Bearer "+strings.Join(tokens, ","))
	kd.knockPolls.Add(1)
	client := &http.Client{Timeout: knockLongPoll}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() == nil {
			kd.logger.Debug("Knock poll failed", "method", "knock-poll", "error", err)
		}
		return false, 0
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body)
		return false, 0
	}
	var blobs map[string]struct {
		Blob string `json:"blob"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&blobs); err != nil {
		return false, 0
	}
	for t, v := range blobs {
		fp, known := byToken[t]
		if !known || v.Blob == "" {
			continue
		}
		got++
		kd.handleKnockBlob(fp, v.Blob)
	}
	return true, got
}

// pollKnocksTick holds one knock poll, and polls again at once after a knock
// came or while a call waits: a busy word must not wait for the next tick. It
// returns by the next tick, so presence keeps its cadence.
func (kd *KeibiDrop) pollKnocksTick(ctx context.Context) {
	until := time.Now().Add(PresenceHeartbeatInterval)
	for ctx.Err() == nil {
		ok, got := kd.pollKnocks(ctx)
		if !ok || (got == 0 && !kd.calling()) || !time.Now().Before(until) {
			return
		}
	}
}

// handleKnockBlob opens a knock from fp and applies the trust policy.
func (kd *KeibiDrop) handleKnockBlob(fp, blob string) {
	logger := kd.logger.With("method", "knock-poll", "peer", identity.ShortCode(fp))
	key, err := crypto.DeriveKnockKey(fp, kd.Identity.Fingerprint)
	if err != nil {
		return
	}
	ct, err := base64.RawURLEncoding.DecodeString(blob)
	if err != nil {
		return
	}
	plain, err := crypto.Decrypt(key, ct)
	if err != nil {
		logger.Warn("Knock did not open", "error", err)
		return
	}
	var k knockBlob
	if err := json.Unmarshal(plain, &k); err != nil {
		return
	}
	age := time.Since(time.Unix(k.SentAt, 0))
	if age > knockMaxAge || age < -knockMaxAge {
		logger.Info("Knock too old, dropped", "age", age.Round(time.Second))
		return
	}
	kd.handleKnock(fp, k)
}

// handleKnock applies the trust policy to one knock: a device of mine connects
// at once; a friend gets a connect_request or a transfer_offer; a blocked
// contact is dropped. A busy word ends this device's call to fp.
func (kd *KeibiDrop) handleKnock(fp string, k knockBlob) {
	logger := kd.logger.With("method", "knock-poll", "peer", identity.ShortCode(fp), "intent", k.Intent)
	if k.Intent == IntentBusy {
		kd.onBusyWord(fp)
		return
	}
	if k.Intent != IntentConnect && k.Intent != IntentSend {
		return
	}
	// The name and kind go on the card only. Anyone who holds both codes can
	// seal a knock, so the saved contact takes them from a session's handshake.
	name := session.CleanPeerName(k.Name)
	kind := session.CleanPeerKind(k.Kind)
	if kd.IsRunning() && kd.connectedPeer() == fp && !kd.peerLeaving.Load() {
		// Already in a session with them: a send offer arrives in band.
		logger.Info("Knock from the connected friend; nothing to do")
		return
	}
	if kd.callingFriend(fp) {
		logger.Info("Knock from the friend this device is calling; both connect, nobody is asked")
		return
	}
	run := func() error {
		if k.Intent == IntentSend {
			kd.preAcceptOffer(fp)
		}
		return kd.connectToContactNoKnock(fp)
	}
	decision := kd.decide(fp, false)
	if decision != decideRefuse && kd.engagedWithOther(fp) {
		// Busy with someone else: nothing connects by itself, and the device
		// that knocked hears busy and stops waiting. The card stays; its
		// accept knocks that device again.
		logger.Info("Knock during another session; the device hears busy")
		decision = decidePrompt
		kd.sendBusy(fp)
		run = func() error { return kd.ConnectToContact(fp) }
	}
	switch decision {
	case decideRefuse:
		logger.Info("Knock refused by policy")
	case decideAuto:
		logger.Info("Knock from a trusted device; connecting")
		go func() {
			if err := run(); err != nil {
				logger.Warn("Connect after the knock failed", "error", err)
			}
		}()
	default:
		r := newPendingRequest(fp, name, kind, k.Intent, requestFromKnock)
		if k.Intent == IntentSend {
			r.Files = k.Files
			if r.Files == nil {
				r.Files = &KnockFiles{}
			}
		}
		r.run = run
		if k.Intent == IntentSend {
			// The sender gives up SendAnswerWait after its knock, so the
			// request expires then, counted from the knock: this side may poll
			// it a presence tick late.
			life := sendRequestLife(k.SentAt, time.Now())
			if life <= 0 {
				logger.Info("Knock to send came after the sender stopped waiting; dropped")
				return
			}
			kd.raiseRequest(r)
			time.AfterFunc(life, func() { kd.lapseRequest(r) })
			return
		}
		kd.raiseRequest(r)
	}
}

// sendRequestLife is how long a request to send stays: until SendAnswerWait
// after the sender knocked (sentAt, Unix seconds), at most SendAnswerWait from
// now, and from now when the knock carries no time.
func sendRequestLife(sentAt int64, now time.Time) time.Duration {
	if sentAt == 0 {
		return SendAnswerWait
	}
	return min(time.Unix(sentAt, 0).Add(SendAnswerWait).Sub(now), SendAnswerWait)
}

// lapseRequest takes away a request that nobody answered in time, unless an
// answer or a newer request from the same device came first.
func (kd *KeibiDrop) lapseRequest(r *pendingRequest) {
	if kd.takeRequestIf(r) {
		closeOnce(r.decline)
		kd.logger.Info("Request lapsed: the sender stopped waiting", "method", "knock-poll",
			"intent", r.Intent, "peer", identity.ShortCode(r.Fingerprint))
	}
}

// connectedPeer returns the code of the peer of the current session, or "".
func (kd *KeibiDrop) connectedPeer() string {
	kd.mu.Lock()
	s := kd.session
	kd.mu.Unlock()
	if s == nil {
		return ""
	}
	return s.PeerFingerprint()
}
