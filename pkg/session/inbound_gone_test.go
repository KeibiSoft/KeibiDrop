// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: A leg the friend closed is marked on the read error path, and the
// ABOUTME: health monitor turns it into one certain verdict.

package session

import (
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	kbc "github.com/KeibiSoft/KeibiDrop/pkg/crypto"
)

func readOnce(c *SecureConn) error {
	_, err := c.Read(make([]byte, 16))
	return err
}

// Only the friend's close marks the leg: not this side's close, not a deadline.
func TestSecureConn_PeerGoneOnlyForTheFriendsClose(t *testing.T) {
	t.Run("the friend closes", func(t *testing.T) {
		near, far := net.Pipe()
		sc := NewSecureConn(near, testkit.RandBytes(t, 32), kbc.CipherChaCha20, NoncePrefixInbound)
		_ = far.Close()
		require.Error(t, readOnce(sc))
		require.True(t, sc.PeerGone())
	})
	t.Run("this side closes", func(t *testing.T) {
		near, far := net.Pipe()
		defer far.Close()
		sc := NewSecureConn(near, testkit.RandBytes(t, 32), kbc.CipherChaCha20, NoncePrefixInbound)
		errc := make(chan error, 1)
		go func() { errc <- readOnce(sc) }()
		_ = sc.Close()
		require.Error(t, <-errc)
		require.False(t, sc.PeerGone())
	})
	t.Run("a read deadline passes", func(t *testing.T) {
		near, far := net.Pipe()
		defer far.Close()
		defer near.Close()
		sc := NewSecureConn(near, testkit.RandBytes(t, 32), kbc.CipherChaCha20, NoncePrefixInbound)
		_ = sc.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
		require.Error(t, readOnce(sc))
		require.False(t, sc.PeerGone())
	})
}

// A dead inbound leg is one verdict: the link goes down once and the callback
// fires once, however many ticks follow.
func TestHealthMonitor_InboundGoneFiresOnceAndMarksDown(t *testing.T) {
	near, far := net.Pipe()
	in := NewSecureConn(near, testkit.RandBytes(t, 32), kbc.CipherChaCha20, NoncePrefixInbound)
	_ = far.Close()
	require.Error(t, readOnce(in))

	m := &HealthMonitor{inbound: in, logger: testkit.DiscardLogger()}
	m.health.Store(int32(HealthHealthy))
	fired := 0
	var changes []ConnectionHealth
	m.OnInboundGone = func(*SecureConn) { fired++ }
	m.OnHealthChange = func(_, cur ConnectionHealth) { changes = append(changes, cur) }
	m.tick()
	m.tick()
	require.Equal(t, 1, fired)
	require.Equal(t, HealthDisconnected, m.Health())
	require.Equal(t, []ConnectionHealth{HealthDisconnected}, changes)
}

// A live inbound leg never fires.
func TestHealthMonitor_LiveInboundDoesNotFire(t *testing.T) {
	near, far := net.Pipe()
	defer far.Close()
	defer near.Close()
	in := NewSecureConn(near, testkit.RandBytes(t, 32), kbc.CipherChaCha20, NoncePrefixInbound)
	m := &HealthMonitor{inbound: in, logger: testkit.DiscardLogger()}
	m.OnInboundGone = func(*SecureConn) { t.Fatal("fired on a live leg") }
	m.TransferStarted() // the tick then skips its heartbeat, so no client is needed
	m.tick()
}

// The verdict comes at the friend's close, not at the next tick: a monitor
// whose next tick is an hour away still fires at once.
func TestHealthMonitor_InboundGoneFiresAtTheClose(t *testing.T) {
	near, far := net.Pipe()
	in := NewSecureConn(near, testkit.RandBytes(t, 32), kbc.CipherChaCha20, NoncePrefixInbound)
	fired := make(chan struct{}, 1)
	m := &HealthMonitor{inbound: in, logger: testkit.DiscardLogger(), Interval: time.Hour}
	m.OnInboundGone = func(*SecureConn) { fired <- struct{}{} }
	m.Start()
	defer m.Stop()
	_ = far.Close()
	require.Error(t, readOnce(in))
	select {
	case <-fired:
	case <-time.After(2 * time.Second):
		t.Fatal("no verdict at the friend's close")
	}
	require.Equal(t, HealthDisconnected, m.Health())
}

// A reconnect replaced the inbound leg, then the friend closed the old one, as
// the responder of a reconnect does: that close is no loss. Before, the old
// monitor took it for one and started a second reconnect right after the first.
func TestHealthMonitor_ClosedLegAReconnectReplacedIsNoLoss(t *testing.T) {
	leg := func() (*SecureConn, net.Conn) {
		near, far := net.Pipe()
		t.Cleanup(func() { _ = near.Close(); _ = far.Close() })
		return NewSecureConn(near, testkit.RandBytes(t, 32), kbc.CipherChaCha20, NoncePrefixInbound), far
	}
	monitorOn := func(s *Session, in *SecureConn, fired *int) *HealthMonitor {
		m := &HealthMonitor{session: s, inbound: in, logger: testkit.DiscardLogger()}
		m.OnInboundGone = func(*SecureConn) { *fired++ }
		return m
	}

	s := &Session{}
	old, oldFar := leg()
	s.SetInboundConn(old)
	var replacedFired int
	m := monitorOn(s, old, &replacedFired)
	fresh, _ := leg()
	s.SetInboundConn(fresh) // the reconnect's new leg
	_ = oldFar.Close()
	require.Error(t, readOnce(old))
	require.False(t, m.inboundLost(), "the close of a replaced leg was taken for a loss")
	require.Zero(t, replacedFired)

	// The guard keeps the real case: the session's own leg closed.
	cur, curFar := leg()
	s.SetInboundConn(cur)
	var curFired int
	m = monitorOn(s, cur, &curFired)
	_ = curFar.Close()
	require.Error(t, readOnce(cur))
	require.True(t, m.inboundLost())
	require.Equal(t, 1, curFired)
}
