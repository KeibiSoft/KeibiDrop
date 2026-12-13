// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	"github.com/stretchr/testify/require"
)

// A joiner's reverse leg is kept only while a creator may take one. Closing the
// window drops one that waits, so it never meets a later Accept.
func TestInboundListener_KeepsAReverseLegOnlyWhileACreatorMayTakeOne(t *testing.T) {
	ln, err := listenInbound("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	il := ln.(*inboundListener)
	dialHello := func() net.Conn {
		c, err := net.Dial("tcp", ln.Addr().String())
		require.NoError(t, err)
		_, err = c.Write(session.ReverseLegHello[:])
		require.NoError(t, err)
		return c
	}

	idle := dialHello()
	defer idle.Close()
	requireClosedByListener(t, idle, "a reverse leg nobody may take")
	requireNothingToAccept(t, ln, "a reverse leg nobody may take")

	il.acceptReverseLegs(true)
	wanted := dialHello()
	defer wanted.Close()
	_ = il.SetDeadline(time.Now().Add(5 * time.Second))
	got, err := ln.Accept()
	_ = il.SetDeadline(time.Time{})
	require.NoError(t, err)
	require.True(t, opensReverseLeg(got, time.Now().Add(time.Second)), "the creator gets the hello")
	_ = got.Close()

	late := dialHello()
	defer late.Close()
	testkit.Eventually(t, 5*time.Second, 5*time.Millisecond, func() bool { return parkedWith(il, session.ReverseLegHello) == 1 },
		"the late reverse leg is parked while the creator may take it")
	il.acceptReverseLegs(false)
	requireClosedByListener(t, late, "a reverse leg parked when the window closed")
	requireNothingToAccept(t, ln, "a reverse leg parked when the window closed")
}

// parkedWith counts the connections parked on l that opened with hello.
func parkedWith(l *inboundListener, hello [5]byte) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, p := range l.parked {
		if p.hello == hello {
			n++
		}
	}
	return n
}

// holdDialBackUntilReverseLeg holds the creator's dial back until the joiner's
// reverse leg went out or bound passes. It reports whether the reverse leg went
// first and counts the reverse legs.
func holdDialBackUntilReverseLeg(t *testing.T, bound time.Duration) (sawReverseFirst *atomic.Bool, reverseDials *atomic.Int32) {
	t.Helper()
	revDialed := make(chan struct{})
	var once sync.Once
	saw, dials := &atomic.Bool{}, &atomic.Int32{}
	prevRev, prevBack := dialReverseLeg.Load(), lanDialBack.Load()
	testkit.Swap(t, dialReverseLeg, func(addr string) (net.Conn, error) {
		c, err := prevRev(addr)
		dials.Add(1)
		once.Do(func() { close(revDialed) })
		return c, err
	})
	testkit.Swap(t, lanDialBack, func(kd *KeibiDrop, logger *slog.Logger, addrs []string) error {
		if bound > 0 {
			select {
			case <-revDialed:
				saw.Store(true)
			case <-time.After(bound):
			}
		}
		return prevBack(kd, logger, addrs)
	})
	return saw, dials
}

func connPort(a net.Addr) int {
	if tcp, ok := a.(*net.TCPAddr); ok {
		return tcp.Port
	}
	return 0
}

// The joiner's inbound is closed. Its reverse leg arrives while the creator's
// dial back is in flight, waits in the creator's listener, and is taken once
// the dial back fails.
func TestLAN_AReverseLegThatArrivesDuringTheDialBackIsTakenWhenItFails(t *testing.T) {
	if testing.Short() {
		t.Skip("a LAN pair on loopback, about 3 s")
	}
	saw, _ := holdDialBackUntilReverseLeg(t, 3*time.Second)
	alice, bob, stop := localPairBlockedJoiner(t)
	defer stop()
	requirePairedLAN(t, alice, bob, 30*time.Second)
	require.True(t, saw.Load(), "the reverse leg went out while the dial back was in flight")
	require.Equal(t, alice.InboundPort(), connPort(bob.session.InboundConn().RemoteAddr()), "bob's inbound is his reverse leg to alice's listener")
}

// The joiner's inbound is open, but the creator's dial back lands after the
// reverse leg went out. The joiner takes the dial back, and the creator drops
// the parked reverse leg.
func TestLAN_ADialBackThatLandsLateIsTakenAndTheReverseLegDropped(t *testing.T) {
	if testing.Short() {
		t.Skip("a LAN pair on loopback, about 2 s")
	}
	saw, _ := holdDialBackUntilReverseLeg(t, 3*time.Second)
	alice, bob, stop := localPairLAN(t, false)
	defer stop()
	requirePairedLAN(t, alice, bob, 30*time.Second)
	require.True(t, saw.Load(), "the reverse leg went out before the dial back landed")
	require.Equal(t, bob.InboundPort(), connPort(bob.session.InboundConn().LocalAddr()), "bob's inbound is alice's dial back to his listener")
	require.Equal(t, bob.InboundPort(), connPort(alice.session.OutboundConn().RemoteAddr()), "alice's outbound is her dial back")
	require.Zero(t, parkedWith(alice.listener.(*inboundListener), session.ReverseLegHello), "no reverse leg left in alice's listener")
}

// A dial back that lands at once (the usual case on one network) means no
// reverse leg at all.
func TestLAN_ADialBackThatLandsAtOnceMeansNoReverseLeg(t *testing.T) {
	if testing.Short() {
		t.Skip("a LAN pair on loopback, about 1 s")
	}
	_, dials := holdDialBackUntilReverseLeg(t, 0)
	alice, bob, stop := localPairLAN(t, false)
	defer stop()
	requirePairedLAN(t, alice, bob, 30*time.Second)
	require.Zero(t, dials.Load(), "a reverse leg was dialed")
}
