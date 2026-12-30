// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: A heartbeat verdict on a dead TCP transport starts the reconnect at
// ABOUTME: once; only a live, starved transport waits on transfers in flight.

package common

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	kbc "github.com/KeibiSoft/KeibiDrop/pkg/crypto"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	cpb "github.com/KeibiSoft/KeibiDrop/pkg/transport/proto/control"
)

// waitState connects cc and waits until it reaches want.
func waitState(t *testing.T, cc *grpc.ClientConn, want connectivity.State) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cc.Connect()
	for s := cc.GetState(); s != want; s = cc.GetState() {
		if !cc.WaitForStateChange(ctx, s) {
			t.Fatalf("client conn stayed %s, want %s", s, want)
		}
	}
}

// deadTransport is the TCP session's client after the friend closed the
// socket: the one-shot dialer cannot hand it out again.
func deadTransport(t *testing.T) *grpc.ClientConn {
	t.Helper()
	cc, err := grpc.NewClient("passthrough:///keibipipe",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			return nil, errors.New("session outbound socket already consumed")
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = cc.Close() })
	waitState(t, cc, connectivity.TransientFailure)
	return cc
}

// liveTransport is a client whose transport is up: heartbeats that fail on it
// are starved, not cut.
func liveTransport(t *testing.T) *grpc.ClientConn {
	t.Helper()
	ln := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(srv.Stop)
	cc, err := grpc.NewClient("passthrough:///keibipipe",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return ln.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = cc.Close() })
	waitState(t, cc, connectivity.Ready)
	return cc
}

// verdictKD is an engine with a block fetch in flight and a reconnect manager
// whose first attempt waits an hour, so the test reads the decision only.
func verdictKD(t *testing.T, cc *grpc.ClientConn) *KeibiDrop {
	t.Helper()
	kd := &KeibiDrop{logger: testkit.TestLogger(t)}
	kd.grpcClientConn = cc
	rm := session.NewReconnectManager(nil, kd.logger)
	rm.Backoff = []time.Duration{time.Hour}
	t.Cleanup(rm.Stop)
	kd.ReconnectManager = rm
	kd.noteFetch(true)
	return kd
}

// The friend closed the TCP session while reads go on over QUIC. The verdict
// must start the reconnect at once: the transfer it would wait on rides the
// other lane, and a late responder used to pair a stale leg.
func TestDisconnect_DeadTCPTransportDoesNotWaitOnTransfers(t *testing.T) {
	kd := verdictKD(t, deadTransport(t))
	kd.onDisconnect()
	require.Equal(t, session.ReconnectStateReconnecting, kd.ReconnectManager.State())
	require.Zero(t, kd.disconnectDeferrals.Load())
}

// A live transport that missed heartbeats behind bulk data keeps the deferral.
func TestDisconnect_StarvedLiveTransportWaitsOnTransfers(t *testing.T) {
	kd := verdictKD(t, liveTransport(t))
	kd.onDisconnect()
	require.Equal(t, session.ReconnectStateConnected, kd.ReconnectManager.State())
	require.EqualValues(t, 1, kd.disconnectDeferrals.Load())
}

// withInboundLeg makes a new conn the inbound leg of kd's session and returns it.
func withInboundLeg(t *testing.T, kd *KeibiDrop) *session.SecureConn {
	t.Helper()
	near, far := net.Pipe()
	t.Cleanup(func() { _ = near.Close(); _ = far.Close() })
	leg := session.NewSecureConn(near, make([]byte, 32), kbc.CipherChaCha20, session.NoncePrefixInbound)
	if kd.session == nil {
		kd.session = &session.Session{}
	}
	kd.session.SetInboundConn(leg)
	return leg
}

// A closed inbound leg starts the reconnect at once: a fetch in flight that
// would defer a heartbeat verdict does not defer this one.
func TestInboundGone_StartsTheReconnect(t *testing.T) {
	kd := verdictKD(t, liveTransport(t))
	kd.onInboundGone(withInboundLeg(t, kd))
	require.Equal(t, session.ReconnectStateReconnecting, kd.ReconnectManager.State())
}

// After this session's friend said goodbye, a closed inbound leg is its leaving.
func TestInboundGone_AfterGoodbyeDoesNothing(t *testing.T) {
	kd := verdictKD(t, liveTransport(t))
	kd.peerLeaving.Store(true)
	kd.onInboundGone(withInboundLeg(t, kd))
	require.Equal(t, session.ReconnectStateConnected, kd.ReconnectManager.State())
}

// The friend closes the old legs as it reconnects. A verdict about a leg that
// a finished reconnect replaced starts no second reconnect.
func TestInboundGone_ForAReplacedLegDoesNothing(t *testing.T) {
	kd := verdictKD(t, liveTransport(t))
	old := withInboundLeg(t, kd)
	withInboundLeg(t, kd) // the reconnect's new leg
	kd.onInboundGone(old)
	require.Equal(t, session.ReconnectStateConnected, kd.ReconnectManager.State())
}

// Every monitor the engine builds carries the callback, the first one and the
// ones a reconnect rebuilds.
func TestInboundGone_WiredIntoTheMonitor(t *testing.T) {
	kd := &KeibiDrop{logger: testkit.TestLogger(t)}
	require.NotNil(t, kd.newConfiguredHealthMonitor(nil, nil, kd.logger).OnInboundGone)
}

// A silent TCP leg with the QUIC lane answering starts the reconnect at once,
// also with a fetch in flight: the fetch waits on the dead leg. The TCP client
// closes, so that fetch fails now and its read moves to the QUIC lane.
func TestTCPSilent_StartsTheReconnectThroughAFetch(t *testing.T) {
	cc := liveTransport(t)
	kd := verdictKD(t, cc)
	kd.onTCPSilent()
	require.Equal(t, session.ReconnectStateReconnecting, kd.ReconnectManager.State())
	require.Zero(t, kd.disconnectDeferrals.Load())
	require.Equal(t, connectivity.Shutdown, cc.GetState(), "the calls on the silent leg end now")
}

// The QUIC lane counts as answering only for a Ping answered after the
// heartbeat that judges the TCP leg went out: a friend that froze answered
// on every lane until it froze. With no such answer yet, the lane is asked.
func TestQUICLaneAnsweredSince(t *testing.T) {
	heartbeat := time.Now()
	before, after := heartbeat.Add(-time.Millisecond).UnixNano(), heartbeat.Add(time.Millisecond).UnixNano()
	bg := context.Background()

	kd := &KeibiDrop{}
	require.False(t, kd.quicLaneAnsweredSince(bg, heartbeat), "never answered, no lane to ask")
	kd.quicPingOK.Store(before)
	require.False(t, kd.quicLaneAnsweredSince(bg, heartbeat), "answered before the heartbeat went out, no lane to ask")
	kd.quicPingOK.Store(after)
	require.True(t, kd.quicLaneAnsweredSince(bg, heartbeat), "answered while the heartbeat waited")

	kd = &KeibiDrop{}
	kd.quicPingOK.Store(before)
	kd.quicControlClient = controlLane(t, quicControlService{kd: kd})
	require.True(t, kd.quicLaneAnsweredSince(bg, heartbeat), "the lane answered when asked")

	kd = &KeibiDrop{}
	kd.quicPingOK.Store(before)
	kd.quicControlClient = controlLane(t, frozenControl{})
	ctx, cancel := context.WithTimeout(bg, 200*time.Millisecond)
	defer cancel()
	require.False(t, kd.quicLaneAnsweredSince(ctx, heartbeat), "a frozen friend's lane answers nothing")
}

// On a full line every question waits in one queue, so a Ping asked before the
// heartbeat is always answered first. That says nothing about the TCP leg. A
// node that sent a film over a 20 Mbit/s line took it for proof and dropped the
// session (Singapore, 2026-12-30).
func TestQUICLaneAnsweredSince_AnOlderQuestionIsNoProof(t *testing.T) {
	slow := &slowControl{asked: make(chan struct{}, 4), answer: make(chan struct{}, 4)}
	kd := &KeibiDrop{}
	kd.quicControlClient = controlLane(t, slow)
	older := testkit.Go(func() error { return kd.PingQUICControl(context.Background()) })
	<-slow.asked
	heartbeat := time.Now()
	slow.answer <- struct{}{}
	require.NoError(t, older(), "the older question is answered while the heartbeat waits")

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	require.False(t, kd.quicLaneAnsweredSince(ctx, heartbeat), "asked before the heartbeat went out")
	<-slow.asked // and the lane was asked again

	close(slow.answer) // the question that was given up can take an answer too
	require.True(t, kd.quicLaneAnsweredSince(t.Context(), heartbeat), "asked and answered while the heartbeat waited")
	kd.quicControlClient = nil
	require.True(t, kd.quicLaneAnsweredSince(t.Context(), heartbeat), "and the answer is kept")
}

// slowControl is the control service behind a slow line: a Ping is answered
// when the test says so, or not at all.
type slowControl struct {
	cpb.UnimplementedControlServer
	asked, answer chan struct{}
}

func (s *slowControl) Ping(ctx context.Context, _ *cpb.PingRequest) (*cpb.PingReply, error) {
	s.asked <- struct{}{}
	select {
	case <-s.answer:
		return &cpb.PingReply{}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// controlLane is a QUIC control channel to srv, over an in-memory pipe.
func controlLane(t *testing.T, srv cpb.ControlServer) *grpc.ClientConn {
	t.Helper()
	ln := bufconn.Listen(1 << 20)
	s := grpc.NewServer()
	cpb.RegisterControlServer(s, srv)
	go func() { _ = s.Serve(ln) }()
	t.Cleanup(s.Stop)
	cc, err := grpc.NewClient("passthrough:///keibipipe",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return ln.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = cc.Close() })
	return cc
}

// frozenControl is the control service of a friend that froze: a Ping waits
// until the caller gives up.
type frozenControl struct{ cpb.UnimplementedControlServer }

func (frozenControl) Ping(ctx context.Context, _ *cpb.PingRequest) (*cpb.PingReply, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// Every monitor the engine builds carries the silent-leg verdict.
func TestTCPSilent_WiredIntoTheMonitor(t *testing.T) {
	kd := &KeibiDrop{logger: testkit.TestLogger(t)}
	hm := kd.newConfiguredHealthMonitor(nil, nil, kd.logger)
	require.NotNil(t, hm.OtherLaneAlive)
	require.NotNil(t, hm.OnTCPSilent)
}
