// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build darwin && !ios && cgo

package common

import (
	"context"
	"net"
	"testing"
	"time"

	cpb "github.com/KeibiSoft/KeibiDrop/pkg/transport/proto/control"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// pingOverLane brings the control lane up from the TCP-derived keys, listening
// and dialing with the engines the environment gives at each call, runs a gRPC
// ping over it, and returns the engines both halves used.
func pingOverLane(t *testing.T, listenGo, dialGo bool) (listened, dialed string) {
	t.Helper()
	alice, bob := handshakenSessionPair(t)
	setGo := func(on bool) {
		if on {
			t.Setenv("KD_QUIC_ENGINE", "go")
		} else {
			t.Setenv("KD_QUIC_ENGINE", "")
		}
	}
	setGo(listenGo)
	ln, err := ListenQUICControl(bob, "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	srv := grpc.NewServer()
	cpb.RegisterControlServer(srv, pingServer{})
	go func() { _ = srv.Serve(ln) }()
	defer srv.Stop()

	setGo(dialGo)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	conn, mc, err := DialQUICControl(ctx, alice, ln.Addr().String())
	require.NoError(t, err)
	defer mc.Close()
	cc, err := grpc.NewClient("passthrough:///quic-control",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return conn, nil }))
	require.NoError(t, err)
	defer cc.Close()
	_, err = cpb.NewControlClient(cc).Ping(ctx, &cpb.PingRequest{})
	require.NoError(t, err, "a ping over the SecureConn lane must succeed")
	return laneEngine(ln), dialEngine(mc)
}

// On a Mac the lane dials through Network.framework and listens on quic-go
// (so peers on quic-go can migrate toward it), under the same SecureConn and
// gRPC as before.
func TestQUICControlLane_DialsOnNetworkFrameworkListensOnQuicGo(t *testing.T) {
	listened, dialed := pingOverLane(t, false, false)
	require.Equal(t, "quic-go", listened)
	require.Equal(t, "network.framework", dialed)
}

// KD_QUIC_ENGINE=go puts both halves on quic-go, and the lane works.
func TestQUICControlLane_GoOverride(t *testing.T) {
	listened, dialed := pingOverLane(t, true, true)
	require.Equal(t, "quic-go", listened)
	require.Equal(t, "quic-go", dialed)
}
