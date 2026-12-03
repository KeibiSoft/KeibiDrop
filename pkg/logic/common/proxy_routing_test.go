// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

package common

import (
	"context"
	"errors"
	"testing"
	"time"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// fakeRouteCli records which client each RPC landed on and optionally fails, so routing is
// testable without a network; unused methods come from the embedded nil interface and panic if called.
type fakeRouteCli struct {
	bindings.KeibiServiceClient
	name  string
	fail  bool
	calls *[]string
}

func (f fakeRouteCli) note(rpc string) error {
	*f.calls = append(*f.calls, f.name+"."+rpc)
	if f.fail {
		return errors.New(f.name + " is down")
	}
	return nil
}

func (f fakeRouteCli) Read(_ context.Context, _ ...grpc.CallOption) (grpc.BidiStreamingClient[bindings.ReadRequest, bindings.ReadResponse], error) {
	return nil, f.note("Read")
}

func (f fakeRouteCli) StreamFile(_ context.Context, _ *bindings.StreamFileRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[bindings.StreamFileResponse], error) {
	return nil, f.note("StreamFile")
}

// TestProviderRouting pins the dual stream provider's routing contract: the reads a
// blocked reader waits on prefer QUIC (fall back to TCP), bulk StreamFile and the
// read-ahead window's lane prefer TCP (fall back to QUIC), single-client unchanged.
func TestProviderRouting(t *testing.T) {
	ctx := context.Background()

	setup := func(bulkDown, fastDown bool) (*ImplFileStreamProvider, *[]string) {
		calls := &[]string{}
		return NewImplStreamProviderDual(
			fakeRouteCli{name: "tcp", fail: bulkDown, calls: calls},
			fakeRouteCli{name: "quic", fail: fastDown, calls: calls},
		), calls
	}

	t.Run("both alive: reads on QUIC, bulk on TCP", func(t *testing.T) {
		sp, calls := setup(false, false)
		_, err := sp.OpenRemoteFile(ctx, 1, "/f")
		require.NoError(t, err)
		_, err = sp.StreamFile(ctx, "/f", 0)
		require.NoError(t, err)
		require.Equal(t, []string{"quic.Read", "tcp.StreamFile"}, *calls)
	})

	t.Run("QUIC dead: reads fall back to TCP", func(t *testing.T) {
		sp, calls := setup(false, true)
		_, err := sp.OpenRemoteFile(ctx, 1, "/f")
		require.NoError(t, err)
		require.Equal(t, []string{"quic.Read", "tcp.Read"}, *calls)
	})

	t.Run("TCP dead: bulk continues over QUIC", func(t *testing.T) {
		sp, calls := setup(true, false)
		_, err := sp.StreamFile(ctx, "/f", 0)
		require.NoError(t, err)
		require.Equal(t, []string{"tcp.StreamFile", "quic.StreamFile"}, *calls)
	})

	t.Run("both dead: the error surfaces (relay reconnect takes over)", func(t *testing.T) {
		sp, _ := setup(true, true)
		_, err := sp.StreamFile(ctx, "/f", 0)
		require.Error(t, err)
	})

	t.Run("both alive: the read-ahead window rides TCP", func(t *testing.T) {
		sp, calls := setup(false, false)
		_, err := sp.OpenRemoteFileBulk(ctx, 1, "/f")
		require.NoError(t, err)
		require.Equal(t, []string{"tcp.Read"}, *calls)
	})

	t.Run("TCP dead: the window falls back to QUIC", func(t *testing.T) {
		sp, calls := setup(true, false)
		_, err := sp.OpenRemoteFileBulk(ctx, 1, "/f")
		require.NoError(t, err)
		require.Equal(t, []string{"tcp.Read", "quic.Read"}, *calls)
	})

	t.Run("single-client provider unchanged", func(t *testing.T) {
		calls := &[]string{}
		sp := NewImplStreamProvider(fakeRouteCli{name: "tcp", calls: calls})
		_, err := sp.OpenRemoteFile(ctx, 1, "/f")
		require.NoError(t, err)
		_, err = sp.StreamFile(ctx, "/f", 0)
		require.NoError(t, err)
		_, err = sp.OpenRemoteFileBulk(ctx, 1, "/f")
		require.NoError(t, err)
		require.Equal(t, []string{"tcp.Read", "tcp.StreamFile", "tcp.Read"}, *calls)
	})
}

// A near link keeps every call on TCP and falls back to the direct QUIC lane
// only while TCP is dead. Before, a near link had no fallback: a TCP blip
// stalled reads until the reconnect, with the QUIC lane up.
func TestProviderRouting_NearLinkSpare(t *testing.T) {
	ctx := context.Background()
	setup := func(tcpDown bool) (*ImplFileStreamProvider, *[]string) {
		calls := &[]string{}
		return NewImplStreamProviderSpare(
			fakeRouteCli{name: "tcp", fail: tcpDown, calls: calls},
			fakeRouteCli{name: "quic", calls: calls},
		), calls
	}
	sp, calls := setup(false)
	_, err := sp.OpenRemoteFile(ctx, 1, "/f")
	require.NoError(t, err)
	_, err = sp.OpenRemoteFileBulk(ctx, 1, "/f")
	require.NoError(t, err)
	_, err = sp.StreamFile(ctx, "/f", 0)
	require.NoError(t, err)
	require.Equal(t, []string{"tcp.Read", "tcp.Read", "tcp.StreamFile"}, *calls, "TCP up: QUIC unused")

	sp, calls = setup(true)
	_, err = sp.OpenRemoteFile(ctx, 1, "/f")
	require.NoError(t, err)
	_, err = sp.OpenRemoteFileBulk(ctx, 1, "/f")
	require.NoError(t, err)
	require.Equal(t, []string{"tcp.Read", "quic.Read", "tcp.Read", "quic.Read"}, *calls, "TCP dead: both fall back")
}

// The factory's route: far or unknown links read on QUIC, near ones on TCP
// with QUIC spare, and a relayed, switched-off or absent lane carries no reads.
func TestRouteReads(t *testing.T) {
	for _, c := range []struct {
		laneUp, relayed, off bool
		rtt                  time.Duration
		want                 readRoute
	}{
		{true, false, false, 0, readsOnQUIC},
		{true, false, false, 200 * time.Millisecond, readsOnQUIC},
		{true, false, false, 2 * time.Millisecond, readsOnTCPSpare},
		{true, true, false, 2 * time.Millisecond, readsOnTCP},
		{true, false, true, 2 * time.Millisecond, readsOnTCP},
		{false, false, false, 2 * time.Millisecond, readsOnTCP},
		{true, true, false, 200 * time.Millisecond, readsOnTCP},
	} {
		require.Equal(t, c.want, routeReads(c.laneUp, c.relayed, c.off, c.rtt), "%+v", c)
	}
}
