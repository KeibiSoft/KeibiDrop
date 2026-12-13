// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: The creator's half of the local-mode key exchange: accept on the listener
// ABOUTME: until a joiner's keys arrive, dropping whatever else the backlog holds.

package common

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"github.com/KeibiSoft/KeibiDrop/internal/seam"
	"io"
	"log/slog"
	"net"
	"strings"
	"time"

	"github.com/KeibiSoft/KeibiDrop/pkg/crypto"
	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
)

// localKeyExchangeWait bounds the read of one accepted connection's keys. The
// joiner writes its keys the moment it connects, so a connection that stays
// silent this long is not the joiner. A variable so the test can shrink it.
var localKeyExchangeWait = seam.New(10 * time.Second)

// acceptLocalKeyExchange accepts on the listener until one connection completes
// the plaintext key exchange. The listener is open from process start, so the
// backlog can hold what reached it before this create: a joiner's handshake dial
// that an earlier attempt never took (2026-09-15: its length prefix decoded as
// "invalid character '\x00'" and the create failed), a scanner, a socket already
// closed. Each such connection is dropped and the next one accepted. The wait for
// the joiner itself has no bound, as before: the other person may click minutes
// later.
func (kd *KeibiDrop) acceptLocalKeyExchange(logger *slog.Logger) error {
	// A cancel ends the wait. Accept does not watch the connect, so a cancelled
	// create stayed in Accept, kept the connect slot ("did not unwind in time")
	// and took the next create's joiner (2026-10-08, local mode).
	abort := kd.connectAbortDone()
	kd.setFirstContact("")
	// Nobody was picked (ListenLAN): several devices may tap at once, and the
	// person picks one (lan_open.go).
	if kd.PeerIPv6IP == "" {
		kd.mu.Lock()
		ln := kd.listener
		kd.mu.Unlock()
		if ln == nil {
			logger.Warn("Listener not open for local key exchange")
			return ErrListenerNotOpen
		}
		return kd.acceptOpenLAN(logger, ln, abort)
	}
	// A joiner whose dial our firewall drops can still take a dial of ours, and
	// then the roles swap (lan_role_swap.go). ends is abort, or also the end of
	// that race when there is a joiner to dial.
	kx := &localKeyExchange{}
	ends, stopOffers := kd.offerRoleSwap(logger, kx, abort)
	defer stopOffers()
	for {
		// Snapshot under kd.mu: a prior bridge-fallback timeout or a concurrent
		// Shutdown can leave the listener nil here. Accept on a nil interface panics.
		kd.mu.Lock()
		ln := kd.listener
		kd.mu.Unlock()
		if ln == nil {
			logger.Warn("Listener not open for local key exchange")
			return ErrListenerNotOpen
		}
		stop := endAcceptOnAbort(ln, ends)
		keyConn, err := ln.Accept()
		stop()
		if kx.swapped() {
			if keyConn != nil {
				keyConn.Close()
			}
			return errRolesSwapped
		}
		if eErr := kx.endedErr(); eErr != nil {
			// A decline on our dial to the joiner ended the attempt.
			if keyConn != nil {
				keyConn.Close()
			}
			return eErr
		}
		if kd.connectAbortRequested() || abortFired(abort) {
			if keyConn != nil {
				keyConn.Close()
			}
			return ErrConnectCancelled
		}
		if err != nil {
			logger.Error("Failed to accept key exchange connection", "error", err)
			return err
		}
		_ = keyConn.SetReadDeadline(time.Now().Add(localKeyExchangeWait.Load()))
		// The joiner's keys come first, so the trust policy runs on its code
		// before this side answers. One exchange runs at a time: another that
		// lands meanwhile is closed.
		ran, err := kx.tryRun(false, func() error { return kd.creatorKeyExchange(logger, keyConn, ends) })
		keyConn.Close()
		if !ran {
			if kx.swapped() {
				// Our dial to the joiner completed the exchange first.
				return errRolesSwapped
			}
			if eErr := kx.endedErr(); eErr != nil {
				return eErr
			}
			logger.Info("A key exchange is already deciding; closing this connection", "remote", keyConn.RemoteAddr())
			continue
		}
		if err == nil {
			logger.Info("Local key exchange complete (create side)")
			return nil
		}
		if errors.Is(err, ErrConnectCancelled) || errors.Is(err, ErrRequestDeclined) || errors.Is(err, session.ErrPeerDeclined) {
			return err
		}
		if kd.connectCancelled.Load() {
			return ErrConnectCancelled
		}
		logger.Info("Local key exchange failed on this connection, accepting again", "error", err)
	}
}

// errPeerRefused ends a gate for a blocked contact: the connection is dropped
// and the creator accepts again.
var errPeerRefused = errors.New("peer refused by the trust policy")

// creatorKeyExchange is the creator's side of a local key exchange: the
// joiner's keys, the trust policy on its code, our keys, then both decisions. A
// joiner without the decision step gets the answer before our keys go out.
func (kd *KeibiDrop) creatorKeyExchange(logger *slog.Logger, keyConn net.Conn, abort <-chan struct{}) error {
	gated, fp, confirm, err := peekLocalPeer(keyConn)
	if err != nil {
		return err
	}
	if fp == "" {
		// Not a key exchange this side can read: let the exchange say so.
		return session.ExchangePublicKeysLocal(kd.session, gated, false)
	}
	decision := kd.localDecision(fp, keyConn.RemoteAddr())
	if decision == decideRefuse {
		logger.Info("LAN peer is blocked; dropping its dial", "peer", identity.ShortCode(fp))
		return errPeerRefused
	}
	if !confirm {
		if decision == decidePrompt {
			r := kd.lanRequest(fp)
			kd.raiseRequest(r)
			logger.Info("LAN peer waits for the person's answer", "peer", identity.ShortCode(fp))
			if err := kd.waitForAnswer(r, abort); err != nil {
				return err
			}
		}
		return session.ExchangePublicKeysLocal(kd.session, gated, false)
	}
	ks, err := session.ExchangeKeysLocal(kd.session, gated, false)
	if err != nil {
		return err
	}
	return kd.pairDecision(logger, keyConn, ks, fp, decision, abort)
}

// peekLocalPeer reads the joiner's key message off keyConn without consuming
// it. It returns a conn that replays what it read, the joiner's code ("" when
// its keys do not parse), and whether it asks for the decisions after the keys.
func peekLocalPeer(keyConn net.Conn) (net.Conn, string, bool, error) {
	var captured bytes.Buffer
	var peek struct {
		PublicKeys map[string]string `json:"public_keys"`
		Confirm    bool              `json:"confirm"`
	}
	if err := session.DecodeKeyExchange(io.TeeReader(keyConn, &captured), &peek); err != nil {
		return nil, "", false, fmt.Errorf("read key exchange: %w", err)
	}
	if peerLeftAfterKeys(keyConn, &captured) {
		return nil, "", false, errPeerLeftBeforeAnswer
	}
	replay := &replayConn{Conn: keyConn, r: io.MultiReader(bytes.NewReader(captured.Bytes()), keyConn)}
	fp, err := fingerprintOfKeyMap(peek.PublicKeys)
	if err != nil {
		fp = ""
	}
	return replay, fp, peek.Confirm, nil
}

// errPeerLeftBeforeAnswer ends an attempt whose device closed its connection
// before this side read its keys: a retry left behind in the listener's queue.
// It raises no prompt, and the listener accepts again.
var errPeerLeftBeforeAnswer = fmt.Errorf("%w: the device left before its keys were read", session.ErrPeerEndedPairing)

// peerLeftProbe bounds the look past the joiner's key message. A joiner that
// left has its close queued behind its keys. A variable so a test can widen it.
var peerLeftProbe = seam.New(3 * time.Millisecond)

// peerLeftAfterKeys reports whether the joiner closed keyConn after its key
// message. A byte that arrives instead is kept in captured, so the replay loses
// nothing. The read deadline goes back to the key exchange's.
func peerLeftAfterKeys(keyConn net.Conn, captured *bytes.Buffer) bool {
	_ = keyConn.SetReadDeadline(time.Now().Add(peerLeftProbe.Load()))
	defer func() { _ = keyConn.SetReadDeadline(time.Now().Add(localKeyExchangeWait.Load())) }()
	var b [1]byte
	n, err := keyConn.Read(b[:])
	if n == 1 {
		captured.WriteByte(b[0])
		return false
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return false
	}
	return err != nil
}

// localDecision is the trust policy of a local pairing with fp at addr. A
// contact picked on the nearby list skips the prompt only from the picked
// address. A pick is consent to try, not identity: beacons are not verified.
func (kd *KeibiDrop) localDecision(fp string, addr net.Addr) string {
	decision := kd.decide(fp, true)
	if decision == decidePrompt && kd.isContact(fp) && kd.pickedPeer(addr) {
		return decideAuto
	}
	return decision
}

func (kd *KeibiDrop) isContact(fp string) bool {
	return kd.AddressBook != nil && kd.AddressBook.Lookup(fp) != nil
}

// lanRequest is the request a LAN pairing raises for fp, named after the hint
// the nearby list gave.
func (kd *KeibiDrop) lanRequest(fp string) *pendingRequest {
	kd.mu.Lock()
	hintName, hintKind := kd.peerHintName, kd.peerHintKind
	kd.mu.Unlock()
	return newPendingRequest(fp, hintName, hintKind, IntentConnect, requestFromLAN)
}

// pairDecision exchanges both decisions of a local pairing with fp and goes on
// only when both accept. No clock runs on either side: people take their time
// to compare words, and only the connect's abort ends the wait.
func (kd *KeibiDrop) pairDecision(logger *slog.Logger, conn net.Conn, ks *session.LocalKeyStream, fp, decision string, abort <-chan struct{}) error {
	_ = conn.SetReadDeadline(time.Time{})
	keepAliveWhileDeciding(conn)
	stop := kd.closeOnAbort(conn)
	defer stop()
	theirs := make(chan error, 1)
	go func() { theirs <- ks.ReadDecision() }()
	ours := make(chan error, 1)
	theirsEnded := make(chan struct{})
	if decision == decideAuto {
		logger.Info("LAN peer is a trusted device; no prompt", "peer", identity.ShortCode(fp))
		ours <- nil
	} else {
		r := kd.lanRequest(fp)
		kd.raiseRequest(r)
		logger.Info("LAN pairing waits for the person's answer, both devices' words on screen", "peer", identity.ShortCode(fp))
		go func() {
			select {
			case <-r.accept:
				ours <- nil
			case <-r.decline:
				ours <- ErrRequestDeclined
			case <-abort:
				kd.takeRequest(fp)
				ours <- ErrConnectCancelled
			case <-theirsEnded:
				kd.takeRequest(fp)
				ours <- ErrConnectCancelled
			}
		}()
	}
	oursIn, theirsIn := false, false
	var gone <-chan error // the other device's end after its accept; nil until then
	for !oursIn || !theirsIn {
		select {
		case err := <-ours:
			oursIn = true
			if sErr := ks.SendDecision(err == nil); sErr != nil && err == nil {
				err = fmt.Errorf("%w (%v)", session.ErrPeerEndedPairing, sErr)
			}
			if err != nil {
				return err
			}
		case err := <-theirs:
			theirsIn = true
			if err != nil {
				close(theirsEnded)
				// Our prompt goes before the error does: a caller that sees the
				// other device's decline finds no request of it left.
				kd.takeRequest(fp)
				logger.Info("LAN pairing ended by the other device", "peer", identity.ShortCode(fp), "error", err)
				return err
			}
			if !oursIn {
				// The other device accepted and waits for our answer. A device
				// that leaves now takes our prompt down.
				gone = watchPeerGone(conn)
			}
		case err := <-gone:
			close(theirsEnded)
			kd.takeRequest(fp)
			logger.Info("LAN pairing ended: the other device left after its accept", "peer", identity.ShortCode(fp), "error", err)
			return fmt.Errorf("%w (it left after its accept: %v)", session.ErrPeerEndedPairing, err)
		}
	}
	if !kd.isContact(fp) {
		kd.setFirstContact(fp)
	}
	logger.Info("Both devices accepted the pairing", "peer", identity.ShortCode(fp))
	return nil
}

// watchPeerGone reads conn once on its own goroutine. Between the two decisions
// the other device sends nothing, so any end of the read means it is gone. The
// caller closes conn when the pairing ends.
func watchPeerGone(conn net.Conn) <-chan error {
	gone := make(chan error, 1)
	go func() {
		var b [1]byte
		_, err := conn.Read(b[:])
		if err == nil {
			err = errors.New("the other device sent data before our answer")
		}
		gone <- err
	}()
	return gone
}

// keepAliveWhileDeciding asks the OS to probe an idle pairing connection, so a
// device that vanished without a close (its network gone, its lid shut) ends
// the wait in about 20 s rather than the OS default of minutes.
func keepAliveWhileDeciding(conn net.Conn) {
	if tc, ok := conn.(interface {
		SetKeepAliveConfig(net.KeepAliveConfig) error
	}); ok {
		_ = tc.SetKeepAliveConfig(net.KeepAliveConfig{Enable: true, Idle: 5 * time.Second, Interval: 5 * time.Second, Count: 3})
	}
}

// setFirstContact records fp as a device both people just accepted in a local
// pairing, to save as a contact once the session is up; "" clears it.
func (kd *KeibiDrop) setFirstContact(fp string) {
	kd.mu.Lock()
	kd.firstContact = fp
	kd.mu.Unlock()
}

// saveFirstContact saves the session's device as a contact once the PQC
// handshake completes, if both people accepted it. A contact already in the
// book stays as it is.
func (kd *KeibiDrop) saveFirstContact(logger *slog.Logger) {
	kd.mu.Lock()
	fp := kd.firstContact
	kd.firstContact = ""
	s := kd.session
	kd.mu.Unlock()
	if fp == "" || s == nil || s.PeerFingerprint() != fp || kd.isContact(fp) {
		return
	}
	if err := kd.saveContact(fp, "", s.PeerName, s.PeerKind, identity.TrustFriend); err != nil {
		logger.Warn("Could not save the device both people accepted", "peer", identity.ShortCode(fp), "error", err)
		return
	}
	logger.Info("Saved the device both people accepted as a contact", "peer", identity.ShortCode(fp))
}

// refreshContactName keeps a saved contact's name and kind as its device
// declared them in this session's handshake, once the session is up.
func (kd *KeibiDrop) refreshContactName(logger *slog.Logger) {
	kd.mu.Lock()
	s := kd.session
	kd.mu.Unlock()
	if s == nil || kd.AddressBook == nil {
		return
	}
	fp := s.PeerFingerprint()
	c := kd.AddressBook.Lookup(fp)
	if c == nil {
		return
	}
	_, _, name, kind := s.PeerInfo()
	if (name == "" || name == c.TheirName) && (kind == "" || kind == c.Kind) {
		return
	}
	if err := kd.AddressBook.Update(fp, func(c *identity.Contact) {
		if name != "" {
			c.TheirName = name
		}
		if kind != "" {
			c.Kind = kind
		}
	}); err != nil {
		return
	}
	if err := kd.AddressBook.Save(); err != nil {
		logger.Warn("Contact name not saved", "peer", identity.ShortCode(fp), "error", err)
	}
}

// pickedPeer reports whether addr is the device the person picked with
// SetPeerDirectAddress (its host, zone aside).
func (kd *KeibiDrop) pickedPeer(addr net.Addr) bool {
	if kd.PeerIPv6IP == "" || addr == nil {
		return false
	}
	tcp, ok := addr.(*net.TCPAddr)
	if !ok {
		return false
	}
	picked, _, _ := strings.Cut(kd.PeerIPv6IP, "%")
	return tcp.IP.Equal(net.ParseIP(picked))
}

// fingerprintOfKeyMap computes the code behind a key exchange message's keys.
func fingerprintOfKeyMap(pk map[string]string) (string, error) {
	raw := make(map[string][]byte, len(pk))
	for k, v := range pk {
		d, err := base64.RawURLEncoding.DecodeString(v) // as session.encodeBase64 writes it
		if err != nil {
			return "", err
		}
		raw[k] = d
	}
	keys, err := crypto.ParsePeerKeys(raw)
	if err != nil {
		return "", err
	}
	return keys.Fingerprint()
}

// replayConn is keyConn with the bytes the gate already read put back in
// front, so ExchangePublicKeysLocal reads the joiner's message as if first.
type replayConn struct {
	net.Conn
	r io.Reader
}

func (c *replayConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// ListenLAN waits for a nearby device to tap this one, then runs the local
// connect behind the trust gate. It returns when a session is up, ctx ends or
// another connect displaces it, and it restores local mode.
func (kd *KeibiDrop) ListenLAN(ctx context.Context) error {
	kd.mu.Lock()
	if kd.inflight != nil || kd.lanListening {
		kd.mu.Unlock()
		return ErrConnectInProgress
	}
	kd.lanListening = true
	kd.lanListenDisplaced.Store(false)
	done := make(chan struct{})
	kd.lanListenDone = done
	kd.mu.Unlock()
	// Local mode is on for the listen only. The listen puts back only what it
	// changed: a person who turns Local mode off meanwhile keeps it off.
	forcedLocal := !kd.IsLocalMode
	if forcedLocal {
		kd.IsLocalMode = true
	}
	defer func() {
		if forcedLocal {
			kd.IsLocalMode = false
		}
		kd.mu.Lock()
		kd.lanListening = false
		kd.lanListenDone = nil
		kd.mu.Unlock()
		close(done)
	}()
	if kd.session == nil {
		return ErrNilPointer
	}
	// Nobody was picked: whoever taps is a stranger until the policy says
	// otherwise, and the round learns its address from the dial.
	kd.PeerIPv6IP = ""
	kd.PeerLocalAddrs = nil
	kd.session.SetExpectedPeerFingerprint("TOFU")
	stop := context.AfterFunc(ctx, kd.CancelPendingConnect)
	defer stop()
	// As originListen: a person's connect or the watchdog's dial ends it.
	err := kd.createRoomAs(originListen)
	if err != nil && !kd.lanListenDisplaced.Load() {
		// Nobody came: leave no "TOFU" marker for the next connect to trip on.
		// A connect that ended the listen set its own marker (a join to a
		// typed address is TOFU too), so that one stays.
		kd.mu.Lock()
		if s := kd.session; s != nil && s.PeerFingerprint() == "TOFU" {
			s.SetExpectedPeerFingerprint("")
		}
		kd.mu.Unlock()
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return err
}

// stopListenLAN ends a ListenLAN in progress and waits for it, so the next
// connect finds local mode as the person left it. It cancels only the listen's
// own connect.
func (kd *KeibiDrop) stopListenLAN() {
	kd.mu.Lock()
	done := kd.lanListenDone
	if p := kd.inflight; done != nil && p != nil && p.origin == originListen {
		kd.connectCancelled.Store(true)
		p.abortCancel()
	}
	kd.mu.Unlock()
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		kd.logger.Warn("LAN listen did not end in time", "method", "listen-lan")
	}
}

// endAcceptOnAbort moves the listener's deadline to now when abort fires, so an
// Accept waiting on it returns, as directAcceptor.stop does. stop ends the watch
// and, if the deadline was moved, clears it again: the listener stays open for
// the next connect.
func endAcceptOnAbort(ln net.Listener, abort <-chan struct{}) (stop func()) {
	dl, ok := ln.(deadlineListener)
	if !ok || abort == nil {
		return func() {}
	}
	quit := make(chan struct{})
	done := make(chan struct{})
	moved := false
	go func() {
		defer close(done)
		select {
		case <-abort:
			_ = dl.SetDeadline(time.Now())
			moved = true
		case <-quit:
		}
	}()
	return func() {
		close(quit)
		<-done
		if moved {
			_ = dl.SetDeadline(time.Time{})
		}
	}
}

// abortFired reports that the abort channel of the connect in flight closed.
// A nil channel (no connect in flight) never fires.
func abortFired(abort <-chan struct{}) bool {
	select {
	case <-abort:
		return true
	default:
		return false
	}
}
