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
	key := testkit.RandBytes(t, 32)
	t.Run("the friend closes", func(t *testing.T) {
		near, far := net.Pipe()
		sc := NewSecureConn(near, key, kbc.CipherChaCha20, NoncePrefixInbound)
		_ = far.Close()
		require.Error(t, readOnce(sc))
		require.True(t, sc.PeerGone())
	})
	t.Run("this side closes", func(t *testing.T) {
		near, far := net.Pipe()
		defer far.Close()
		sc := NewSecureConn(near, key, kbc.CipherChaCha20, NoncePrefixInbound)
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
		sc := NewSecureConn(near, key, kbc.CipherChaCha20, NoncePrefixInbound)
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
	m.OnInboundGone = func() { fired++ }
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
	m.OnInboundGone = func() { t.Fatal("fired on a live leg") }
	m.TransferStarted() // the tick then skips its heartbeat, so no client is needed
	m.tick()
}
