// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

package common

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
)

// autoConnectTuning holds the watchdog intervals. Tests shrink them.
type autoConnectTuning struct {
	poll           time.Duration // liveness poll while connected or deferring
	initialBackoff time.Duration // first retry delay after a failed dial
	maxBackoff     time.Duration // backoff cap
	rearmGrace     time.Duration // continuous downtime before a re-dial after a session existed

	// absentPoll is how often presence is re-checked once the peer has been
	// absent longer than maxBackoff, and absentDialEvery is the safety-net
	// dial that runs anyway, so a peer whose presence stopped for a reason of
	// its own is still found.
	absentPoll      time.Duration
	absentDialEvery time.Duration
}

// defaultAutoConnectTuning: the rearm grace stays above the ReconnectManager
// retry window, so the watchdog never dials while reconnect still owns the
// session.
var defaultAutoConnectTuning = autoConnectTuning{
	poll:           5 * time.Second,
	initialBackoff: 5 * time.Second,
	maxBackoff:     2 * time.Minute,
	rearmGrace:     90 * time.Second,

	absentPoll:      30 * time.Second,
	absentDialEvery: 30 * time.Minute,
}

// ResolveContact maps a saved contact name (case-insensitive) or fingerprint
// to the contact's fingerprint.
func (kd *KeibiDrop) ResolveContact(nameOrFingerprint string) (string, error) {
	if kd.AddressBook == nil {
		return "", fmt.Errorf("no address book: auto_connect_peer needs a persistent identity (incognito off)")
	}
	for _, c := range kd.AddressBook.List() {
		if strings.EqualFold(c.Name, nameOrFingerprint) {
			return c.Fingerprint, nil
		}
	}
	if c := kd.AddressBook.Lookup(nameOrFingerprint); c != nil {
		return c.Fingerprint, nil
	}
	return "", fmt.Errorf("auto_connect_peer %q is not a saved contact; add it with add-contact or save-contact", nameOrFingerprint)
}

// StartAutoConnect resolves AutoConnectPeer and arms the connect watchdog.
// A no-op when the field is empty. Returns an error when the value does not
// resolve to a saved contact, so frontends can surface a clear message at
// startup instead of a silent dead loop.
func (kd *KeibiDrop) StartAutoConnect(ctx context.Context) error {
	target := kd.AutoConnectPeer
	if target == "" {
		return nil
	}
	fp, err := kd.ResolveContact(target)
	if err != nil {
		kd.logger.Error("Auto-connect disabled", "peer", target, "error", err)
		return err
	}
	logger := kd.logger.With("method", "auto-connect", "peer", target)
	// One loop per process. A second arm (a saved contact while the startup
	// arm runs) would dial beside the first; the running loop keeps its target
	// for this session, as KD_SetAutoConnectPeer documents.
	if !kd.autoConnectArmed.CompareAndSwap(false, true) {
		logger.Info("Auto-connect already armed, keeping its target for this session")
		return nil
	}
	logger.Info("Auto-connect armed")
	kd.autoConnectPaused.Store(false)
	kd.autoConnectTarget.Store(&fp)
	go kd.autoConnectLoop(ctx, defaultAutoConnectTuning,
		func() error { return kd.watchdogDial(fp) },
		kd.IsRunning,
		kd.reconnectBusy)
	return nil
}

// ArmAutoConnectAtStart arms the connect watchdog when an app starts. The
// configured peer (auto_connect_peer: a name or a code) wins. With none
// configured, the one own device saved (trust mine, not blocked) is the
// target, so own devices paired on a build that never armed them come back
// after a restart. With two or more own devices nothing is guessed. The
// error is StartAutoConnect's, for a configured peer that is not saved.
func (kd *KeibiDrop) ArmAutoConnectAtStart(ctx context.Context, configured string) error {
	if configured == "" {
		configured = kd.soleOwnDevice()
	}
	if configured == "" {
		return nil
	}
	kd.AutoConnectPeer = configured
	return kd.StartAutoConnect(ctx)
}

// soleOwnDevice returns the code of the one own device in the address book
// (trust mine, not blocked), or "" when there is none or more than one.
func (kd *KeibiDrop) soleOwnDevice() string {
	if kd.AddressBook == nil {
		return ""
	}
	fp := ""
	for _, c := range kd.AddressBook.List() {
		if c.Trust != identity.TrustMine || c.Blocked() {
			continue
		}
		if fp != "" {
			return ""
		}
		fp = c.Fingerprint
	}
	return fp
}

// watchdogDial is the loop's connect. It never displaces a connect a person
// or an agent started, and it joins one already running to its own peer.
func (kd *KeibiDrop) watchdogDial(fp string) error {
	if kd.AddressBook == nil || kd.AddressBook.Lookup(fp) == nil {
		return fmt.Errorf("contact not found in address book")
	}
	if err := kd.setPeerFingerprint(fp, originWatchdog); err != nil {
		return err
	}
	kd.watchdogKnock(fp)
	return kd.noRoomYet(fp, kd.connect(originWatchdog))
}

// errOnlineNoRoom ends a dial to a friend that is online and has no room for
// this device: it is connected with someone else and can be free at any moment.
var errOnlineNoRoom = errors.New("the friend is online and has no room for this device yet")

// noRoomYet marks the error of a dial that found no room with errOnlineNoRoom
// when the relay sees the friend online.
func (kd *KeibiDrop) noRoomYet(fp string, err error) error {
	if errors.Is(err, ErrPeerNotOnRelay) {
		if present, _ := kd.contactPresent(fp); present {
			return fmt.Errorf("%w: %w", errOnlineNoRoom, err)
		}
	}
	return err
}

// watchdogKnock knocks an own device before the loop's dial, as quick-connect
// does: an own device takes the knock and comes by itself. Without it a device
// that had not armed the loop on its side never came, and each dial waited out
// its relay room alone (2026-12-13: four dials of 63 s after a restart). A
// friend gets no knock from the loop: every knock to a friend is a prompt.
func (kd *KeibiDrop) watchdogKnock(fp string) {
	c := kd.AddressBook.Lookup(fp)
	if c == nil || c.Trust != identity.TrustMine || kd.linkUpWithOther(fp) {
		return
	}
	if err := kd.Knock(fp, IntentConnect, nil); err != nil && !errors.Is(err, ErrNotFound) {
		kd.logger.Info("Knock before the auto-connect dial failed; dialing anyway", "method", "auto-connect", "error", err)
	}
}

// PauseAutoConnect parks the watchdog after a person cancelled its dial from
// the connect screen. It resumes once a session exists again, so a drop after
// a manual connect is still followed; a fresh StartAutoConnect arms unpaused.
func (kd *KeibiDrop) PauseAutoConnect() {
	if kd.autoConnectArmed.Load() {
		kd.autoConnectPaused.Store(true)
		kd.logger.Info("Auto-connect paused until the next session", "method", "auto-connect")
	}
}

// peerKnownAbsent reports that the auto-connect target is a saved contact this
// process has seen online and the relay has not seen for longer than it keeps
// a heartbeat. It is the same rule the bridge-leg gate uses, so the daemon has
// one definition of "absent" and both sides of the loop agree. Everything it
// cannot be sure about reads as present, which is the old behaviour.
func (kd *KeibiDrop) peerKnownAbsent() bool {
	fp := kd.autoConnectTarget.Load()
	if fp == nil || *fp == "" {
		return false
	}
	park, _ := kd.shouldParkBridgeLeg(*fp)
	return !park
}

// reconnectBusy reports whether the reconnect machinery currently owns the
// session: while it retries or waits for the peer, the watchdog must not dial.
func (kd *KeibiDrop) reconnectBusy() bool {
	kd.mu.Lock()
	rm := kd.ReconnectManager
	kd.mu.Unlock()
	if rm == nil {
		return false
	}
	switch rm.State() {
	case session.ReconnectStateReconnecting, session.ReconnectStateWaitingPeer:
		return true
	default:
		return false
	}
}

// autoConnectLoop keeps one contact connected: dial with exponential backoff, or
// soon again when the friend is only busy (errOnlineNoRoom), then sit idle while
// the session runs. Transient drops belong to the
// ReconnectManager; the loop re-dials only after the session has been down a
// full rearm grace with no reconnect in progress (reconnect gave up). A peer
// that said goodbye leaves no reconnect to defer to, so the loop redials on
// the next poll: measured, the grace alone cost 90 of the 112 s a laptop took
// to come back after a clean box restart.
func (kd *KeibiDrop) autoConnectLoop(ctx context.Context, tun autoConnectTuning,
	dial func() error, isRunning func() bool, busy func() bool) {
	logger := kd.logger.With("method", "auto-connect")
	// The loop ends only with its context. Say so, and let the armed flag
	// follow: a dead loop that still read as armed made the state line promise
	// "will keep trying" and refused a re-arm (0.4.8, 2026-09-16).
	defer func() {
		logger.Info("Auto-connect watchdog stopped", "reason", ctx.Err())
		kd.autoConnectArmed.Store(false)
	}()
	backoff := tun.initialBackoff
	hadSession := false
	deferred := false // logged once per stretch of dials refused as in-flight
	var idleSince time.Time
	// absentSince is when the relay last stopped reporting the peer online, and
	// lastAbsentDial when the safety net last ran.
	var absentSince, lastAbsentDial time.Time

	for ctx.Err() == nil {
		switch {
		case isRunning():
			hadSession = true
			idleSince = time.Time{}
			absentSince, lastAbsentDial = time.Time{}, time.Time{}
			backoff = tun.initialBackoff
			kd.autoConnectPaused.Store(false)
			if !sleepCtx(ctx, tun.poll) {
				return
			}
		case kd.autoConnectPaused.Load():
			// A person cancelled the dial. Their word stands until a session
			// exists again.
			if !sleepCtx(ctx, tun.poll) {
				return
			}
		case busy():
			idleSince = time.Time{}
			if !sleepCtx(ctx, tun.poll) {
				return
			}
		case hadSession && idleSince.IsZero():
			idleSince = time.Now()
			if !sleepCtx(ctx, tun.poll) {
				return
			}
		case hadSession && !kd.peerSaidGoodbye.Load() && time.Since(idleSince) < tun.rearmGrace:
			if !sleepCtx(ctx, tun.poll) {
				return
			}
		default:
			// A dial at this point creates a room for the whole Timeout budget
			// and parks a paid bridge leg every round inside it. For a contact
			// the relay has not seen in over a minute that is ten minutes of
			// ledger traffic for a session that cannot happen: the tm-1 NAS did
			// it for nine days. Hold the dial while they are away, and keep a
			// safety net so a peer whose presence stopped for its own reasons
			// is still found.
			if kd.peerKnownAbsent() {
				now := time.Now()
				if absentSince.IsZero() {
					absentSince, lastAbsentDial = now, now
					logger.Info("Peer is not present on the relay; holding the dial")
				}
				if now.Sub(lastAbsentDial) < tun.absentDialEvery {
					wait := tun.poll
					if now.Sub(absentSince) >= tun.maxBackoff {
						wait = tun.absentPoll
					}
					if !sleepCtx(ctx, wait) {
						return
					}
					continue
				}
				lastAbsentDial = now
				logger.Info("Peer still absent; dialing anyway",
					"absent_for", now.Sub(absentSince).Round(time.Second))
			} else if !absentSince.IsZero() {
				logger.Info("Peer is present again", "absent_for", time.Since(absentSince).Round(time.Second))
				absentSince, lastAbsentDial = time.Time{}, time.Time{}
			}

			// The goodbye is consumed here, not on every running poll: a poll that
			// landed between the peer's goodbye and the session's end cleared the
			// flag and cost the full rearm grace (measured 2026-09-09 on the box:
			// 95 s to redial after a clean disconnect, against 8 s the times the
			// poll fell on the other side of that gap).
			kd.peerSaidGoodbye.Store(false)
			logger.Info("Auto-connect dialing")
			if err := dial(); err != nil {
				if errors.Is(err, ErrConnectInProgress) {
					// Another caller holds the connect (a click, an agent). Not a
					// failed dial: poll again, and keep the backoff where it was.
					if !deferred {
						logger.Info("Auto-connect deferred: a connect is already in flight")
						deferred = true
					}
					if !sleepCtx(ctx, tun.poll) {
						return
					}
					continue
				}
				deferred = false
				if errors.Is(err, errOnlineNoRoom) {
					// Doubled, the pause was 80 s when the friend was free again
					// and wanted to connect (2026-12-28).
					backoff = tun.initialBackoff
				}
				logger.Warn("Auto-connect attempt failed", "error", err, "retry_in", backoff)
				if !sleepCtx(ctx, backoff) {
					return
				}
				backoff *= 2
				if backoff > tun.maxBackoff {
					backoff = tun.maxBackoff
				}
				continue
			}
			deferred = false
			idleSince = time.Time{}
		}
	}
}

// sleepCtx sleeps d or returns false when ctx ends first.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
