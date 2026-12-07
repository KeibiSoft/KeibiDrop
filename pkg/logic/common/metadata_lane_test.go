// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"context"
	"net"
	"sync/atomic"
	"testing"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

// quicLanePeer is the peer at the end of the QUIC lane. It takes every Notify
// and counts the calls.
type quicLanePeer struct {
	bindings.UnimplementedKeibiServiceServer
	calls atomic.Int32
}

func (p *quicLanePeer) Notify(context.Context, *bindings.NotifyRequest) (*bindings.NotifyResponse, error) {
	p.calls.Add(1)
	return &bindings.NotifyResponse{Status: "ok"}, nil
}

// tcpLaneEndsWith is the TCP lane. Every Notify ends with err.
type tcpLaneEndsWith struct {
	bindings.KeibiServiceClient
	err error
}

func (c tcpLaneEndsWith) Notify(context.Context, *bindings.NotifyRequest, ...grpc.CallOption) (*bindings.NotifyResponse, error) {
	return nil, c.err
}

func startQUICLanePeer(t *testing.T, peer bindings.KeibiServiceServer) *grpc.ClientConn {
	t.Helper()
	ln := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	bindings.RegisterKeibiServiceServer(srv, peer)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(srv.Stop)
	cc, err := grpc.NewClient("passthrough:///quic-lane",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return ln.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = cc.Close() })
	return cc
}

// An answer from the peer on the TCP lane is final, because the QUIC lane
// reaches the same peer. Only a lane failure sends the notify again on QUIC.
func TestMetadataSend_OnlyALaneFailureTakesTheQUICLane(t *testing.T) {
	peer := &quicLanePeer{}
	quic := startQUICLanePeer(t, peer)
	type laneCase struct {
		name     string
		tcpErr   error
		wantQUIC bool
	}
	cases := []laneCase{
		{"refused edit", status.Error(codes.FailedPrecondition, "failed precondition"), false},
		{"read-only share", status.Error(codes.PermissionDenied, "share is read-only"), false},
		{"not found", status.Error(codes.NotFound, "not found"), false},
		{"invalid argument", status.Error(codes.InvalidArgument, "invalid argument"), false},
		{"transport down", status.Error(codes.Unavailable, "transport is closing"), true},
		{"deadline", status.Error(codes.DeadlineExceeded, "context deadline exceeded"), true},
		{"cancelled", status.Error(codes.Canceled, "context canceled"), true},
	}
	testkit.RunTable(t, cases, func(tc laneCase) string { return tc.name },
		func(t *testing.T, tc laneCase) error {
			peer.calls.Store(0)
			kd := newBareKD()
			kd.session = &session.Session{GRPCClient: tcpLaneEndsWith{err: tc.tcpErr}}
			kd.quicControlClient = quic
			_, err := kd.sendNotify(context.Background(), &bindings.NotifyRequest{Path: "/doc.txt"})
			if tc.wantQUIC {
				require.NoError(t, err, tc.name)
				require.EqualValues(t, 1, peer.calls.Load(), tc.name)
				require.EqualValues(t, 1, kd.QUICMetadataSent(), tc.name)
				return nil
			}
			require.Equal(t, status.Code(tc.tcpErr), status.Code(err), tc.name)
			require.Zero(t, peer.calls.Load(), "%s: the peer's answer must not cross the link twice", tc.name)
			return nil
		})

	// No session: the QUIC lane carries the notify.
	peer.calls.Store(0)
	kd := newBareKD()
	kd.quicControlClient = quic
	_, err := kd.sendNotify(context.Background(), &bindings.NotifyRequest{Path: "/doc.txt"})
	require.NoError(t, err)
	require.EqualValues(t, 1, peer.calls.Load())
}
