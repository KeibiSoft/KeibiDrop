// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: A reconnect keeps a direct QUIC lane: the conns in use finish their
// ABOUTME: work on their keys, new conns get the new keys, the old client closes late.

package common

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	cpb "github.com/KeibiSoft/KeibiDrop/pkg/transport/proto/control"
)

func pingLane(cc *grpc.ClientConn) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := cpb.NewControlClient(cc).Ping(ctx, &cpb.PingRequest{})
	return err
}

func hasConn(conns []*session.SecureConn, c *session.SecureConn) bool {
	for _, x := range conns {
		if x == c {
			return true
		}
	}
	return false
}

// carriedLane is a direct lane on loopback: kdD dials, kdL listens with the
// full server, as the friend of a session does.
func carriedLane(t *testing.T) (kdD, kdL *KeibiDrop, alice, bob *session.Session, peer string, qln *quicControlListener) {
	t.Helper()
	t.Setenv("KD_QUIC_ENGINE", "go")
	alice, bob = handshakenSessionPair(t)
	kdL = foldLanePeer(t, bob)
	kdD = foldLanePeer(t, alice)
	qln, _ = listenFoldLane(t, kdL, nil)
	kdL.mu.Lock()
	kdL.quicServerFull = true
	kdL.mu.Unlock()
	peer = qln.Addr().String()
	kdD.mu.Lock()
	kdD.quicPeerAddr = peer
	kdD.mu.Unlock()
	ok, err := kdD.dialQUICControlWithRetry(kdD.ctx, kdD.quicGen.Load(), peer)
	require.NoError(t, err)
	require.True(t, ok, "lane up")
	return kdD, kdL, alice, bob, peer, qln
}

// The reconnect keeps the lane. Before, it closed the client and stopped the
// server at once, and the fetches in flight on the lane failed with them.
func TestQUICLane_KeptThroughAReconnect(t *testing.T) {
	grace := quicRetireGrace.Load()
	quicRetireGrace.Store(200 * time.Millisecond)
	t.Cleanup(func() { quicRetireGrace.Store(grace) })
	kdD, kdL, alice, bob, peer, qln := carriedLane(t)
	kdD.mu.Lock()
	old, oldSC := kdD.quicControlClient, kdD.quicControlSC
	kdD.mu.Unlock()
	oldAccepted := qln.LastAccepted()

	// The reconnect begins: both sides take their lane conns out of the fold
	// set, then the handshake derives new keys.
	kdD.retireQUICFoldMembers()
	kdL.retireQUICFoldMembers()
	require.False(t, hasConn(kdD.quicFoldConns(), oldSC), "the dial side left the fold set")
	require.False(t, hasConn(kdL.quicFoldConns(), oldAccepted), "the accepted side left the fold set")
	k := testkit.RandBytes(t, 32)
	alice.SEKOutboundQUIC, bob.SEKInboundQUIC = k, k
	require.True(t, kdL.carryQUICLane(), "a direct lane with the full server is kept")
	require.NoError(t, pingLane(old), "the kept lane serves through the reconnect")

	// The new lane comes up on the new keys and replaces the kept client.
	g := kdD.laneGen.Load()
	ok, err := kdD.dialQUICControlWithRetry(kdD.ctx, kdD.quicGen.Load(), peer)
	require.NoError(t, err)
	require.True(t, ok, "the new lane verifies on the new keys")
	kdD.mu.Lock()
	cur := kdD.quicControlClient
	kdD.mu.Unlock()
	require.NotSame(t, old, cur)
	require.Equal(t, g+1, kdD.laneGen.Load(), "the pools move to the new lane")
	require.NoError(t, pingLane(old), "a read still on the kept client finishes")
	require.NoError(t, testkit.Poll(5*time.Second, 20*time.Millisecond, func() bool {
		return old.GetState() == connectivity.Shutdown
	}, "the kept client to close after its grace"))
	require.NoError(t, pingLane(cur))
}

// A kept client whose new lane never comes up ends after quicCarryMax, so its
// old keys do not serve for good.
func TestQUICLane_KeptClientEndsWhenNoNewLaneComes(t *testing.T) {
	maxKeep := quicCarryMax.Load()
	quicCarryMax.Store(100 * time.Millisecond)
	t.Cleanup(func() { quicCarryMax.Store(maxKeep) })
	kdD, _, _, _, _, _ := carriedLane(t)
	kdD.mu.Lock()
	old := kdD.quicControlClient
	kdD.mu.Unlock()

	kdD.retireQUICFoldMembers()
	// The self-heal redial may bring a lane up on the current keys at once.
	require.NoError(t, testkit.Poll(5*time.Second, 20*time.Millisecond, func() bool {
		kdD.mu.Lock()
		defer kdD.mu.Unlock()
		return kdD.quicControlClient != old && old.GetState() == connectivity.Shutdown
	}, "the kept client to be demoted and closed"))
}

// A failure seen on a client a newer lane replaced does not demote the new one.
func TestDemoteQUICControl_LeavesANewerClient(t *testing.T) {
	kd := &KeibiDrop{logger: testkit.TestLogger(t)}
	cur := liveTransport(t)
	kd.quicControlClient = cur
	kd.demoteQUICControl(deadTransport(t), errors.New("the replaced lane failed"))
	require.Same(t, cur, kd.quicControlClient)
	require.NotEqual(t, connectivity.Shutdown, cur.GetState())
}
