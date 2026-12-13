// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: Local mode with the creator's inbound closed: the creator dials the joiner, the key
// ABOUTME: exchange runs on that connection, and the two sides change roles for the rest of the connect.

package common

import (
	"context"
	"errors"
	"github.com/KeibiSoft/KeibiDrop/internal/seam"
	"io"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
)

// A creator whose firewall drops the joiner's dial (Windows on a Public
// network) dials the picked joiner and opens with session.RoleSwapHello. A
// joiner whose own dial has not connected takes it, and the two swap roles.

// roleSwapEvery is the creator's wait before each role-swap dial. A joiner that
// reaches the creator finishes the key exchange within it, so a working pair
// never swaps. A variable so tests can shrink it.
var roleSwapEvery = seam.New(2 * time.Second)

// roleSwapLinger is how long a joiner whose dial failed still takes a role
// swap: the creator's next dial, with room. A variable so tests can shrink it.
var roleSwapLinger = seam.New(5 * time.Second)

// roleSwapOffer lets a creator dial the joiner it waits for. Tests switch it
// off to stand in for a creator that predates it.
var roleSwapOffer = seam.New(true)

// dialKeyExchange is the joiner's dial for the key exchange. A variable so a
// test can hold it, as a firewall that drops the dial holds it.
var dialKeyExchange = seam.New(func(addr string, logger *slog.Logger) (net.Conn, error) {
	return session.DialWithStableAddr("tcp", addr, 15*time.Second, logger)
})

// errRolesSwapped ends a creator's key exchange that ran on its own dial to the
// joiner: the creator goes on as the joiner.
var errRolesSwapped = errors.New("local key exchange ran on the creator's dial: roles swapped")

// roleSwapListener is a listener that can take role-swap dials
// (inboundListener).
type roleSwapListener interface {
	deadlineListener
	acceptRoleSwap(on bool)
}

// localKeyExchange lets one of a creator's two key exchanges run at a time: the
// one on the joiner's dial or the one on our role-swap dial. A second one is
// turned away: one prompt per side per attempt.
type localKeyExchange struct {
	mu    sync.Mutex
	busy  bool
	done  bool
	swap  bool
	ended error // a decline that ended the attempt (endsAttempt)
}

// tryRun performs exchange unless another one runs, one completed, or a
// decline ended the attempt (ran false). swap marks the exchange on our own
// dial.
func (x *localKeyExchange) tryRun(swap bool, exchange func() error) (ran bool, err error) {
	x.mu.Lock()
	if x.done || x.busy || x.ended != nil {
		x.mu.Unlock()
		return false, nil
	}
	x.busy = true
	x.mu.Unlock()
	err = exchange()
	x.mu.Lock()
	x.busy = false
	switch {
	case err == nil:
		x.done, x.swap = true, swap
	case endsAttempt(err):
		x.ended = err
	}
	x.mu.Unlock()
	return true, err
}

// running reports an exchange in progress, completed, or ended by a decline:
// no new one starts.
func (x *localKeyExchange) running() bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.busy || x.done || x.ended != nil
}

// endedErr is the decline that ended the attempt, or nil.
func (x *localKeyExchange) endedErr() error {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.ended
}

// endsAttempt reports a decision that ends the whole pairing attempt on this
// side: a decline, ours or the other device's.
func endsAttempt(err error) bool {
	return errors.Is(err, ErrRequestDeclined) || errors.Is(err, session.ErrPeerDeclined)
}

func (x *localKeyExchange) finished() bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.done
}

func (x *localKeyExchange) swapped() bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.done && x.swap
}

// roleSwapAddr is the listener of the joiner the person picked
// (SetPeerDirectAddress), or "" when there is none: ListenLAN waits for whoever
// taps and has no address to dial.
func (kd *KeibiDrop) roleSwapAddr() string {
	if !roleSwapOffer.Load() || !kd.IsLocalMode || kd.PeerIPv6IP == "" || kd.session == nil || kd.session.PeerPort <= 0 {
		return ""
	}
	return net.JoinHostPort(kd.PeerIPv6IP, strconv.Itoa(kd.session.PeerPort))
}

// offerRoleSwap dials the picked joiner every roleSwapEvery until stop. ends
// closes when the connect aborts or our dial completed the key exchange; with
// no joiner to dial, ends is abort itself.
func (kd *KeibiDrop) offerRoleSwap(logger *slog.Logger, kx *localKeyExchange, abort <-chan struct{}) (ends <-chan struct{}, stop func()) {
	addr := kd.roleSwapAddr()
	if addr == "" {
		return abort, func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	end := make(chan struct{})
	var endOnce sync.Once
	closeEnd := func() { endOnce.Do(func() { close(end) }) }
	// An abort ends the accept loop's wait at once, also while a dial is in
	// flight.
	go func() {
		select {
		case <-abort:
			closeEnd()
			cancel()
		case <-ctx.Done():
		}
	}()
	done := make(chan struct{})
	every := roleSwapEvery.Load()
	go func() {
		defer close(done)
		t := time.NewTimer(every)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			if kx.running() {
				// An exchange decides (or is done): no second prompt this
				// attempt.
				if kx.finished() || kx.endedErr() != nil {
					return
				}
				t.Reset(every)
				continue
			}
			ok, err := kd.dialRoleSwap(ctx, logger, addr, kx)
			if ok || kx.endedErr() != nil {
				// Done, or a decline on our dial: either way the accept loop
				// stops.
				closeEnd()
				return
			}
			if kx.finished() || ctx.Err() != nil {
				return
			}
			if err != nil {
				logger.Debug("Role swap not taken", "addr", addr, "error", err)
			}
			t.Reset(every)
		}
	}()
	return end, func() {
		cancel()
		<-done
	}
}

// dialRoleSwap offers one role swap: the hello, then, if the joiner takes the
// offer, the key exchange and the decisions as the accept loop runs them on a
// joiner's dial (creatorKeyExchange). ok reports a completed key exchange.
func (kd *KeibiDrop) dialRoleSwap(ctx context.Context, logger *slog.Logger, addr string, kx *localKeyExchange) (ok bool, err error) {
	conn, err := (&net.Dialer{Timeout: lanDialBackTimeout}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if _, err := conn.Write(session.RoleSwapHello[:]); err != nil {
		return false, err
	}
	// A joiner that takes the offer writes its key message at once. One that
	// does not (it reached us, or it is not connecting) closes the connection.
	_ = conn.SetReadDeadline(time.Now().Add(lanDialBackTimeout))
	ran, err := kx.tryRun(true, func() error { return kd.creatorKeyExchange(logger, conn, ctx.Done()) })
	if !ran || err != nil {
		return false, err
	}
	logger.Info("Local key exchange ran on our dial: the joiner cannot reach our listener, so we join and it creates", "addr", addr)
	return true, nil
}

// joinLocalKeyExchange runs the joiner's key exchange on our dial to peerAddr
// or, until that dial connects, on the creator's role-swap dial. swapped
// reports the second: we go on as the creator.
func (kd *KeibiDrop) joinLocalKeyExchange(logger *slog.Logger, peerAddr string) (swapped bool, err error) {
	kd.setFirstContact("")
	dialed := make(chan keyDial, 1)
	// Read the dial on this goroutine: the dial goroutine can outlive this call
	// (a dial held by a firewall), and a test that swaps dialKeyExchange back
	// must not race with it.
	dial := dialKeyExchange.Load()
	go func() {
		c, err := dial(peerAddr, logger)
		dialed <- keyDial{c, err}
	}()
	offers, stopOffers := kd.takeRoleSwaps()
	var conn net.Conn
	var dialErr error
	var linger <-chan time.Time
	abort := kd.connectAbortDone()
	for conn == nil {
		select {
		case r := <-dialed:
			dialed = nil
			if r.err == nil {
				conn = r.conn
				continue
			}
			logger.Error("Failed to dial for key exchange", "addr", peerAddr, "error", r.err)
			dialErr = r.err
			if offers == nil {
				stopOffers()
				return false, dialErr
			}
			// A creator our dial cannot reach may still dial us.
			linger = time.After(roleSwapLinger.Load())
		case c, ok := <-offers:
			if !ok {
				// The listener stopped handing them over: only our dial is
				// left.
				offers = nil
				if dialed == nil {
					stopOffers()
					return false, dialErr
				}
				continue
			}
			conn, swapped = c, true
		case <-linger:
			stopOffers()
			return false, dialErr
		case <-abort:
			stopOffers()
			if dialed != nil {
				go closeLateDial(dialed)
			}
			return false, ErrConnectCancelled
		}
	}
	stopOffers()
	if swapped && dialed != nil {
		go closeLateDial(dialed)
	}
	defer conn.Close()
	if swapped {
		logger.Info("The creator dialed us: our dial cannot reach its listener, so we create and it joins", "remote", conn.RemoteAddr())
	}
	// The other device answers our key message at once, 0.5.x included, and
	// pairDecision clears this deadline for the person's decision. A listener
	// that never answers fails the join instead of hanging it.
	_ = conn.SetReadDeadline(time.Now().Add(localKeyExchangeWait.Load()))
	stop := kd.closeOnAbort(conn)
	ks, err := session.ExchangeKeysLocal(kd.session, conn, true)
	stop()
	if err != nil {
		return false, err
	}
	// The creator's code is known now, on either path: the same trust policy as
	// on the creator's side, and our person decides on its words too.
	fp, err := kd.session.PeerPubKeys.Fingerprint()
	if err != nil {
		return false, err
	}
	decision := kd.localDecision(fp, conn.RemoteAddr())
	if decision == decideRefuse {
		logger.Info("LAN peer is blocked; ending the pairing", "peer", identity.ShortCode(fp))
		return false, errPeerRefused
	}
	if !ks.Confirm {
		// A creator that predates the decisions: our person still decides on
		// its words; a decline ends it here.
		if decision == decidePrompt {
			r := kd.lanRequest(fp)
			kd.raiseRequest(r)
			logger.Info("LAN peer waits for the person's answer", "peer", identity.ShortCode(fp))
			if err := kd.waitForAnswer(r, abort); err != nil {
				return false, err
			}
		}
		return swapped, nil
	}
	if err := kd.pairDecision(logger, conn, ks, fp, decision, abort); err != nil {
		return false, err
	}
	return swapped, nil
}

// keyDial is the result of the joiner's dial for the key exchange.
type keyDial struct {
	conn net.Conn
	err  error
}

// closeLateDial closes what a dial we no longer wait for brings.
func closeLateDial(dialed <-chan keyDial) {
	if r := <-dialed; r.conn != nil {
		_ = r.conn.Close()
	}
}

// takeRoleSwaps opens our listener to role-swap dials and hands over each one
// that comes from the creator we picked. stop closes the listener to them again
// and drops any not taken. With no listener that can take them, offers is nil.
func (kd *KeibiDrop) takeRoleSwaps() (offers <-chan net.Conn, stop func()) {
	kd.mu.Lock()
	ln := kd.listener
	kd.mu.Unlock()
	rl, ok := ln.(roleSwapListener)
	if !ok || kd.PeerIPv6IP == "" {
		return nil, func() {}
	}
	rl.acceptRoleSwap(true)
	out := make(chan net.Conn)
	quit := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer close(out)
		endAccept := endAcceptOnAbort(rl, quit)
		defer endAccept()
		for {
			c, err := rl.Accept()
			if err != nil {
				return
			}
			// Nothing else is due on our listener before our own handshake leg:
			// what is not the picked creator's role swap is stale or a
			// stranger's.
			if !kd.pickedPeer(c.RemoteAddr()) || !opensRoleSwap(c) {
				_ = c.Close()
				continue
			}
			select {
			case out <- c:
			case <-quit:
				_ = c.Close()
				return
			}
		}
	}()
	var once sync.Once
	return out, func() {
		once.Do(func() {
			close(quit)
			<-done
			rl.acceptRoleSwap(false)
		})
	}
}

// opensRoleSwap reads the first five bytes of c and reports whether they are
// the role-swap hello. The listener sniffed them already, so they are at hand.
func opensRoleSwap(c net.Conn) bool {
	var b [5]byte
	_ = c.SetReadDeadline(time.Now().Add(lanDialBackTimeout))
	_, err := io.ReadFull(c, b[:])
	_ = c.SetReadDeadline(time.Time{})
	return err == nil && b == session.RoleSwapHello
}
