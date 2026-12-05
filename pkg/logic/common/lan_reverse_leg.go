// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: Local mode with the joiner's inbound closed: the joiner dials the creator a
// ABOUTME: second time, and the creator takes that connection as its outbound leg.

package common

import (
	"errors"
	"fmt"
	"github.com/KeibiSoft/KeibiDrop/internal/seam"
	"io"
	"log/slog"
	"net"
	"time"

	"github.com/KeibiSoft/KeibiDrop/pkg/session"
)

// In local mode there is no bridge, so a joiner whose firewall drops the
// creator's dial back dials the creator again with session.ReverseLegHello. The
// creator runs its outbound handshake on that connection.

// lanDialBackTimeout bounds the creator's dial back to a joiner in local mode.
// A LAN listener answers within milliseconds; a dropped dial must not hold the
// creator for 15 s.
const lanDialBackTimeout = 2 * time.Second

// reverseLegWait bounds both ends of a reverse leg: the creator's wait for the
// joiner's second dial and the joiner's wait for the handshake on it.
var reverseLegWait = seam.New(10 * time.Second)

// lanAcceptWait is how long a local-mode joiner waits for the dial back before
// it also dials the reverse leg. An early reverse leg waits in the creator's
// listener until the dial back fails. A variable for tests.
var lanAcceptWait = time.Second

// reverseLegAccept lets a creator take a reverse leg. Tests switch it off to
// stand in for a creator that predates it.
var reverseLegAccept = seam.New(true)

// lanDialBack is the creator's dial back to a local-mode joiner. A variable so
// a test can hold it.
var lanDialBack = seam.New(func(kd *KeibiDrop, logger *slog.Logger, addrs []string) error {
	return kd.dialPeerDirectWithin(logger, addrs, lanDialBackTimeout)
})

// dialReverseLeg dials the creator at addr again with the reverse-leg hello. An
// older creator closes it or stays silent. A variable so a test can see when it
// goes out.
var dialReverseLeg = seam.New(func(addr string) (net.Conn, error) {
	conn, err := net.DialTimeout("tcp", addr, lanDialBackTimeout)
	if err != nil {
		return nil, err
	}
	if _, err := conn.Write(session.ReverseLegHello[:]); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
})

// openToReverseLegs lets the listener keep a joiner's reverse leg from before
// the dial back until closeIt. Closing drops any parked leg, so none waits for
// a later Accept.
func (kd *KeibiDrop) openToReverseLegs() (closeIt func()) {
	kd.mu.Lock()
	ln := kd.listener
	kd.mu.Unlock()
	rl, ok := ln.(interface{ acceptReverseLegs(on bool) })
	if !ok {
		return func() {}
	}
	rl.acceptReverseLegs(true)
	return func() { rl.acceptReverseLegs(false) }
}

// lanInboundLeg takes a local-mode joiner's inbound leg: the creator's dial
// back, or after lanAcceptWait our reverse leg to addr. The creator writes its
// handshake on exactly one; that one is the leg, the other is closed.
func (kd *KeibiDrop) lanInboundLeg(logger *slog.Logger, ln deadlineListener, addr string) error {
	revWait := reverseLegWait.Load()
	deadline := time.Now().Add(lanAcceptWait + revWait)
	accepted := make(chan net.Conn)
	quit := make(chan struct{})
	acceptDone := make(chan struct{})
	_ = ln.SetDeadline(deadline)
	go func() {
		defer close(acceptDone)
		for {
			c, err := ln.Accept()
			if err != nil {
				return // the deadline or the stop below: the timers decide
			}
			select {
			case accepted <- c:
			case <-quit:
				_ = c.Close()
				return
			}
		}
	}()
	var rev net.Conn // the reverse leg, closed on the way out unless it won
	revReady := make(chan *peekConn, 1)
	revErr := make(chan error, 1)
	defer func() {
		close(quit)
		_ = ln.SetDeadline(time.Now())
		<-acceptDone
		_ = ln.SetDeadline(time.Time{})
		if rev != nil {
			_ = rev.Close()
		}
	}()
	revTimer := time.NewTimer(lanAcceptWait)
	defer revTimer.Stop()
	overall := time.NewTimer(time.Until(deadline))
	defer overall.Stop()
	abort := kd.connectAbortDone()
	for {
		select {
		case c := <-accepted:
			// The creator's dial back (or a stray the sniff let through): its
			// handshake decides.
			if err := handshakeOrClose(kd.session, c); err != nil {
				if errors.Is(err, session.ErrPeerTooOld) {
					return err
				}
				logger.Warn("LAN inbound handshake failed, waiting on", "error", err)
				continue
			}
			return nil
		case <-revTimer.C:
			c, err := dialReverseLeg.Load()(addr)
			if err != nil {
				logger.Info("Reverse leg dial failed; waiting on for a dial back", "addr", addr, "error", err)
				continue
			}
			rev = c
			go func(p *peekConn) {
				if err := p.peek(time.Until(deadline)); err != nil {
					revErr <- err
					return
				}
				revReady <- p
			}(newPeekConn(c))
			logger.Info("No dial back yet; dialed the reverse leg as well", "addr", addr)
		case p := <-revReady:
			// The creator's dial back failed and it took our reverse leg.
			stop := kd.closeOnAbort(p)
			err := session.PerformInboundHandshakeWait(kd.session, p, revWait)
			stop()
			if err != nil {
				logger.Info("Reverse leg handshake failed; waiting on for a dial back", "error", err)
				_ = rev.Close()
				rev = nil
				continue
			}
			rev = nil // the leg: kept
			logger.Info("LAN connected on a reverse leg: the creator took our second dial as its outbound leg", "addr", addr)
			return nil
		case err := <-revErr:
			// Closed or silent: a creator that predates the reverse leg, or one
			// whose dial back connected after all.
			logger.Info("No handshake on the reverse leg", "error", err)
			if rev != nil {
				_ = rev.Close()
				rev = nil
			}
		case <-overall.C:
			return fmt.Errorf("inbound accept timed out: no dial back and no reverse leg within %s", lanAcceptWait+revWait)
		case <-abort:
			return ErrConnectCancelled
		}
	}
}

// acceptReverseLeg takes the joiner's second dial as our outbound leg: the next
// connection that opens with the hello, within reverseLegWait. Anything else
// the listener hands over in the meantime is closed.
func (kd *KeibiDrop) acceptReverseLeg(logger *slog.Logger) error {
	kd.mu.Lock()
	ln := kd.listener
	kd.mu.Unlock()
	if ln == nil {
		return ErrListenerNotOpen
	}
	dl, ok := ln.(deadlineListener)
	if !ok {
		return ErrListenerNotOpen
	}
	// One deadline for the whole wait: a silent connection cannot stretch it.
	deadline := time.Now().Add(reverseLegWait.Load())
	_ = dl.SetDeadline(deadline)
	defer func() { _ = dl.SetDeadline(time.Time{}) }()
	for {
		c, err := ln.Accept()
		if err != nil {
			return err
		}
		if !opensReverseLeg(c, deadline) {
			logger.Info("Not the joiner's reverse leg, closing it", "remote", c.RemoteAddr())
			_ = c.Close()
			continue
		}
		if err := session.PerformOutboundHandshakeOnConn(kd.session, c); err != nil {
			_ = c.Close()
			return err
		}
		return nil
	}
}

// opensReverseLeg reads the first five bytes of c, by deadline, and reports
// whether they are the reverse-leg hello.
func opensReverseLeg(c net.Conn, deadline time.Time) bool {
	var b [5]byte
	_ = c.SetReadDeadline(deadline)
	_, err := io.ReadFull(c, b[:])
	_ = c.SetReadDeadline(time.Time{})
	return err == nil && b == session.ReverseLegHello
}
