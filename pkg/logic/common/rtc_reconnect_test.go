// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: A reconnect ends with the WebRTC re-offer, and a lane swap in
// ABOUTME: flight takes no verdict: it closes the legs it leaves on purpose.

package common

import (
	"net"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/config"
	kbc "github.com/KeibiSoft/KeibiDrop/pkg/crypto"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
)

// A reconnect offers the WebRTC lane again. Before, nothing called the
// re-offer, and a browser friend's session stayed on the bridge for good
// after its first blip.
func TestOnReconnected_OffersTheWebRTCLaneAgain(t *testing.T) {
	called := make(chan struct{}, 1)
	prev := rtcReofferHook.Load()
	rtcReofferHook.Store(func(*KeibiDrop) { called <- struct{}{} })
	t.Cleanup(func() { rtcReofferHook.Store(prev) })

	kd := &KeibiDrop{logger: testkit.TestLogger(t)}
	// Registered first, so it runs after the pipes close: a server stop waits
	// for a handshake that reads its pipe.
	t.Cleanup(func() {
		kd.mu.Lock()
		hm, srv, cc := kd.HealthMonitor, kd.grpcServer, kd.grpcClientConn
		kd.mu.Unlock()
		if hm != nil {
			hm.Stop()
		}
		if srv != nil {
			srv.Stop()
		}
		if cc != nil {
			_ = cc.Close()
		}
	})
	s, err := session.InitSession(kd.logger, config.OutboundPort, config.InboundPort)
	require.NoError(t, err)
	for _, set := range []func(*session.SecureConn){s.SetOutboundConn, s.SetInboundConn} {
		near, far := net.Pipe()
		t.Cleanup(func() { _ = near.Close(); _ = far.Close() })
		set(session.NewSecureConn(near, make([]byte, 32), kbc.CipherChaCha20, session.NoncePrefixOutbound))
	}
	kd.session = s

	kd.onReconnected()
	select {
	case <-called:
	default:
		t.Fatal("the reconnect did not offer the WebRTC lane again")
	}
}

// The friend closes its bridge legs as a lane swap moves the session onto
// WebRTC. With the verdict at the close, that started a full reconnect in the
// middle of the swap. A swap in flight now takes no verdict.
func TestDisconnect_DuringALaneSwapDoesNothing(t *testing.T) {
	kd := verdictKD(t, liveTransport(t))
	leg := withInboundLeg(t, kd)
	kd.rtcLeg = &rtcLegHolder{swapping: true}
	kd.onInboundGone(leg)
	require.Equal(t, session.ReconnectStateConnected, kd.ReconnectManager.State())

	kd.rtcLeg.mu.Lock()
	kd.rtcLeg.swapping = false
	kd.rtcLeg.mu.Unlock()
	kd.onInboundGone(leg) // the same close after the swap ended is a loss
	require.Equal(t, session.ReconnectStateReconnecting, kd.ReconnectManager.State())
}
