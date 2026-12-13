// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"errors"
	"fmt"
	"github.com/KeibiSoft/KeibiDrop/internal/seam"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
)

// The open listener (ListenLAN, nobody picked) holds several attempts, each
// with its own card, and keeps their keys out of the session until the person
// picks one. A trusted device skips the prompt only while no other waits.

// maxHeldAttempts caps the devices that can wait at once; one more hears busy
// at once. A variable so a test can shrink it.
var maxHeldAttempts = 5

// strangerCardsPerMinute caps the new strangers that get a card each minute
// across all devices: an attacker can make a new identity per attempt. Beyond
// it a stranger hears busy. A variable so a test can shrink it.
var strangerCardsPerMinute = seam.New(3)

// maxReadingAttempts caps the accepted connections whose keys are read at
// once. Past it a connection waits in the listener, which has its own caps. A
// variable so a test can shrink it.
var maxReadingAttempts = 8

// errAttemptLeft ends the finish of an attempt that left the hold first.
var errAttemptLeft = errors.New("the device left before its pairing finished")

// heldAttempt is one device's attempt on the open listener.
type heldAttempt struct {
	fp     string
	conn   net.Conn                // the accepted connection
	gated  net.Conn                // replays what the peek read
	ks     *session.LocalKeyStream // its keys (not stored) and its decision; nil for an older joiner
	auto   bool                    // a contact marked mine or always accept
	req    *pendingRequest         // its card, nil while it has none
	theirs chan error              // the other device's decision, once it is read
	gone   chan struct{}           // closed when the attempt leaves the hold
	once   sync.Once
}

func (a *heldAttempt) release() { a.once.Do(func() { close(a.gone) }) }

// openLAN is the state of one open-listener create.
type openLAN struct {
	kd     *KeibiDrop
	s      *session.Session // the session of this create, read once under kd.mu
	logger *slog.Logger
	ln     net.Listener
	abort  <-chan struct{}

	mu   sync.Mutex
	held map[string]*heldAttempt // by device code; under mu

	reading chan struct{} // one token per connection whose keys are read (take)

	ready chan *heldAttempt // picked by the person, or the trusted device alone
	end   chan error        // a decline of the only device waiting ends the create

	quit       chan struct{} // ends the acceptor
	acceptErr  chan error    // the listener failed
	acceptDone chan struct{} // the acceptor returned
	stopDL     func()        // undoes the acceptor's listener deadline
}

// acceptOpenLAN is acceptLocalKeyExchange for the open listener.
func (kd *KeibiDrop) acceptOpenLAN(logger *slog.Logger, ln net.Listener, abort <-chan struct{}) error {
	kd.mu.Lock()
	s := kd.session
	kd.mu.Unlock()
	if s == nil {
		return ErrNilPointer
	}
	o := &openLAN{kd: kd, s: s, logger: logger, ln: ln, abort: abort,
		held: make(map[string]*heldAttempt), reading: make(chan struct{}, maxReadingAttempts),
		ready: make(chan *heldAttempt, 64), end: make(chan error, 1)}
	o.startAccepting()
	defer o.stopAccepting()
	for {
		select {
		case <-abort:
			o.endAll(nil, false)
			return ErrConnectCancelled
		case err := <-o.acceptErr:
			o.endAll(nil, false)
			logger.Error("Failed to accept key exchange connection", "error", err)
			return err
		case err := <-o.end:
			o.endAll(nil, false)
			return err
		case a := <-o.ready:
			err := o.finish(a)
			if err == nil {
				o.endAll(a, true)
				logger.Info("Local key exchange complete (create side)")
				return nil
			}
			if errors.Is(err, ErrConnectCancelled) || (endsAttempt(err) && o.heldCount() == 0) {
				o.endAll(nil, false)
				return err
			}
			if !errors.Is(err, errAttemptLeft) {
				logger.Info("The picked device did not finish the pairing; still waiting", "peer", identity.ShortCode(a.fp), "error", err)
			}
			o.startAccepting()
		}
	}
}

// startAccepting runs the acceptor until stopAccepting.
func (o *openLAN) startAccepting() {
	if o.quit != nil {
		return
	}
	quit, accErr, done := make(chan struct{}), make(chan error, 1), make(chan struct{})
	o.quit, o.acceptErr, o.acceptDone = quit, accErr, done
	o.stopDL = endAcceptOnAbort(o.ln, quit)
	go func() {
		defer close(done)
		for {
			// A token before each accept: a device that opens many connections
			// and sends nothing holds a few of our goroutines, not thousands.
			select {
			case o.reading <- struct{}{}:
			case <-quit:
				return
			}
			c, err := o.ln.Accept()
			select {
			case <-quit:
				<-o.reading
				if c != nil {
					_ = c.Close()
				}
				return
			default:
			}
			if err != nil {
				<-o.reading
				accErr <- err
				return
			}
			go func() {
				defer func() { <-o.reading }()
				o.take(c, quit)
			}()
		}
	}()
}

// stopAccepting ends the acceptor and gives the listener its deadline back,
// before the winner can dial its handshake on it.
func (o *openLAN) stopAccepting() {
	if o.quit == nil {
		return
	}
	close(o.quit)
	<-o.acceptDone
	o.stopDL()
	o.quit, o.acceptErr, o.acceptDone, o.stopDL = nil, nil, nil, nil
}

// take reads one accepted connection's keys and holds the attempt.
func (o *openLAN) take(c net.Conn, quit <-chan struct{}) {
	_ = c.SetReadDeadline(time.Now().Add(localKeyExchangeWait.Load()))
	gated, fp, confirm, err := peekLocalPeer(c)
	if err != nil || fp == "" {
		o.logger.Info("Open listener: not a pairing attempt, or its device already left", "remote", c.RemoteAddr(), "error", err)
		_ = c.Close()
		return
	}
	d := o.kd.localDecision(fp, c.RemoteAddr())
	if d == decideRefuse {
		o.logger.Info("LAN peer is blocked; dropping its dial", "peer", identity.ShortCode(fp))
		_ = c.Close()
		return
	}
	keepAliveWhileDeciding(c)
	a := &heldAttempt{fp: fp, conn: c, gated: gated, auto: d == decideAuto,
		theirs: make(chan error, 1), gone: make(chan struct{})}
	o.mu.Lock()
	select {
	case <-quit:
		// A device is finishing its pairing: this one hears busy.
		o.mu.Unlock()
		_ = session.SendLocalBusy(c)
		closeAfterAnswer(c)
		return
	default:
	}
	old := o.held[fp]
	if old == nil && len(o.held) >= maxHeldAttempts {
		o.mu.Unlock()
		o.logger.Info("Open listener: too many devices wait; this one hears busy", "peer", identity.ShortCode(fp))
		_ = session.SendLocalBusy(c)
		closeAfterAnswer(c)
		return
	}
	o.held[fp] = a
	o.mu.Unlock()
	if old != nil {
		o.drop(old, "a newer attempt from the same device replaced it")
	}
	if confirm {
		ks, err := session.ExchangeKeysLocalHeld(o.s, gated)
		if err != nil {
			o.drop(a, fmt.Sprintf("key exchange: %v", err))
			return
		}
		a.ks = ks
		go o.readTheirs(a)
	}
	_ = c.SetReadDeadline(time.Time{})
	o.offer(a)
}

// offer readies the trusted device that waits alone, and gives every other
// attempt its card.
func (o *openLAN) offer(a *heldAttempt) {
	o.mu.Lock()
	held := o.held[a.fp] == a
	alone := held && len(o.held) == 1
	o.mu.Unlock()
	if !held {
		return
	}
	if a.auto && alone {
		o.logger.Info("LAN peer is a trusted device and no other device waits; no prompt", "peer", identity.ShortCode(a.fp))
		o.ready <- a
		return
	}
	if !o.kd.isContact(a.fp) && !o.kd.allowStrangerCard(a.fp) {
		o.logger.Info("Open listener: too many new devices this minute; this one hears busy", "peer", identity.ShortCode(a.fp))
		if a.ks != nil {
			_ = a.ks.SendBusy()
		} else {
			_ = session.SendLocalBusy(a.conn)
		}
		o.dropAnswered(a, "too many new devices this minute")
		return
	}
	r := newPendingRequest(a.fp, "", "", IntentConnect, requestFromLAN)
	if !alone {
		// The surface's hint names one tapping device; with others waiting,
		// each card carries its own contact name or words.
		r.Name = o.kd.contactOrWords(a.fp)
	}
	o.mu.Lock()
	a.req = r
	o.mu.Unlock()
	o.kd.raiseRequest(r)
	o.logger.Info("LAN pairing waits for the person's answer, both devices' words on screen", "peer", identity.ShortCode(a.fp))
	go func() {
		select {
		case <-r.accept:
			o.ready <- a
		case <-r.decline:
			// The person said no, or a newer attempt of this device took the
			// card.
			if o.isHeld(a) {
				if a.ks != nil {
					_ = a.ks.SendDecision(false)
				}
				o.dropAnswered(a, "declined by the person")
				if o.heldCount() == 0 {
					o.endWith(ErrRequestDeclined) // the only device waiting: the create ends, as before
				}
			}
		case <-a.gone:
		}
	}()
}

// readTheirs reads the other device's decision. After an accept it watches the
// connection, so a device that leaves before this side answers takes its card
// down (see watchPeerGone).
func (o *openLAN) readTheirs(a *heldAttempt) {
	err := a.ks.ReadDecision()
	a.theirs <- err
	if err != nil {
		if o.isHeld(a) {
			o.drop(a, fmt.Sprintf("the other device ended the pairing: %v", err))
			if endsAttempt(err) && o.heldCount() == 0 {
				o.endWith(err) // the only device waiting declined: the create ends, as before
			}
		}
		return
	}
	select {
	case <-a.gone:
		return
	default:
	}
	leave := watchPeerGone(a.conn)
	select {
	case err := <-leave:
		if o.isHeld(a) {
			o.drop(a, fmt.Sprintf("the other device left after its accept: %v", err))
		}
	case <-a.gone:
	}
}

// finish pairs with a, the device the person picked (or the trusted one alone).
func (o *openLAN) finish(a *heldAttempt) error {
	// The key exchange connection ends with the pairing, as on the picked path:
	// after a cancel the other device sees the close and takes its prompt down.
	defer func() { _ = a.conn.Close() }()
	// No attempt is taken from here on: the winner dials its handshake on this
	// same listener right after our answer.
	o.stopAccepting()
	o.mu.Lock()
	if o.held[a.fp] != a {
		o.mu.Unlock()
		return errAttemptLeft
	}
	delete(o.held, a.fp)
	r := a.req
	o.mu.Unlock()
	a.release()
	if r != nil {
		o.kd.takeRequestIf(r)
	}
	if a.ks == nil {
		// A joiner that predates the decisions: our keys are our answer.
		return session.ExchangePublicKeysLocal(o.s, a.gated, false)
	}
	if err := a.ks.StorePeerKeys(o.s); err != nil {
		return err
	}
	if err := a.ks.SendDecision(true); err != nil {
		return fmt.Errorf("%w (%v)", session.ErrPeerEndedPairing, err)
	}
	select {
	case err := <-a.theirs:
		if err != nil {
			return err
		}
	case <-o.abort:
		return ErrConnectCancelled
	}
	if !o.kd.isContact(a.fp) {
		o.kd.setFirstContact(a.fp)
	}
	o.logger.Info("Both devices accepted the pairing", "peer", identity.ShortCode(a.fp))
	return nil
}

func (o *openLAN) heldCount() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.held)
}

// endWith ends the create with err, once.
func (o *openLAN) endWith(err error) {
	select {
	case o.end <- err:
	default:
	}
}

func (o *openLAN) isHeld(a *heldAttempt) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.held[a.fp] == a
}

// drop takes a out of the hold, takes its card down, and closes it.
func (o *openLAN) drop(a *heldAttempt, why string) { o.leave(a, why, false) }

// dropAnswered is drop after our last word to the other device (busy, a
// decline): the close lets that word reach it (closeAfterAnswer).
func (o *openLAN) dropAnswered(a *heldAttempt, why string) { o.leave(a, why, true) }

func (o *openLAN) leave(a *heldAttempt, why string, answered bool) {
	o.mu.Lock()
	if o.held[a.fp] == a {
		delete(o.held, a.fp)
	}
	r := a.req
	o.mu.Unlock()
	a.release()
	if r != nil {
		o.kd.takeRequestIf(r)
	}
	if answered {
		closeAfterAnswer(a.conn)
	} else {
		_ = a.conn.Close()
	}
	o.logger.Info("Open listener: an attempt left the hold", "peer", identity.ShortCode(a.fp), "why", why)
}

// endAll ends every held attempt but winner: busy when another device won,
// a plain close when the connect itself ended.
func (o *openLAN) endAll(winner *heldAttempt, busy bool) {
	o.mu.Lock()
	rest := make([]*heldAttempt, 0, len(o.held))
	for _, a := range o.held {
		if a != winner {
			rest = append(rest, a)
		}
	}
	o.mu.Unlock()
	for _, a := range rest {
		if !busy {
			o.drop(a, "the connect ended")
			continue
		}
		if a.ks != nil {
			_ = a.ks.SendBusy()
		} else {
			_ = session.SendLocalBusy(a.conn)
		}
		o.dropAnswered(a, "another device was picked")
	}
}

// contactOrWords names fp by its contact label, else by its safety words.
func (kd *KeibiDrop) contactOrWords(fp string) string {
	if kd.AddressBook != nil {
		if c := kd.AddressBook.Lookup(fp); c != nil {
			return c.Label()
		}
	}
	return SafetyWordsString(fp)
}

// allowStrangerCard reports whether stranger fp may get a card now: it already
// had one this minute, or fewer than strangerCardsPerMinute others did.
func (kd *KeibiDrop) allowStrangerCard(fp string) bool {
	kd.mu.Lock()
	defer kd.mu.Unlock()
	now := time.Now()
	for k, at := range kd.strangerCards {
		if now.Sub(at) >= time.Minute {
			delete(kd.strangerCards, k)
		}
	}
	if _, seen := kd.strangerCards[fp]; seen {
		return true
	}
	if len(kd.strangerCards) >= strangerCardsPerMinute.Load() {
		return false
	}
	if kd.strangerCards == nil {
		kd.strangerCards = make(map[string]time.Time)
	}
	kd.strangerCards[fp] = now
	return true
}

// answerDrainWait bounds the read that follows our last word on a connection.
// A variable so a test can shrink it.
var answerDrainWait = 2 * time.Second

// closeAfterAnswer closes c so the answer just written reaches the other side:
// on Windows a close with unread bytes sends a reset that drops it. It sends
// FIN, drains until the peer closes or answerDrainWait passes, then closes.
func closeAfterAnswer(c net.Conn) (done <-chan struct{}) {
	d := make(chan struct{})
	go func() {
		defer close(d)
		if hc, ok := c.(interface{ CloseWrite() error }); ok {
			_ = hc.CloseWrite()
		}
		_ = c.SetReadDeadline(time.Now().Add(answerDrainWait))
		_, _ = io.Copy(io.Discard, c)
		_ = c.Close()
	}()
	return d
}
