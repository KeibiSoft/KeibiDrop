// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package session

import (
	"context"
	"log/slog"
	"testing"
	"time"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// skewedPeer answers heartbeats with a clock that is ahead by ahead. Each
// answer first waits for its delay and then adds its bias, so a slow answer
// carries a wrong clock and the test sees which sample the monitor keeps.
type skewedPeer struct {
	bindings.KeibiServiceClient
	ahead   time.Duration
	answers []skewedAnswer
	n       int
}

type skewedAnswer struct {
	delay time.Duration
	bias  time.Duration
}

func (p *skewedPeer) Heartbeat(_ context.Context, req *bindings.HeartbeatRequest, _ ...grpc.CallOption) (*bindings.HeartbeatResponse, error) {
	a := p.answers[p.n%len(p.answers)]
	p.n++
	time.Sleep(a.delay)
	now := time.Now().Add(p.ahead + a.bias)
	return &bindings.HeartbeatResponse{
		Timestamp:    uint64(now.UnixNano()), //nolint:gosec // G115: UnixNano is positive after 1970
		ReqTimestamp: req.Timestamp,
		Seq:          req.Seq,
	}, nil
}

// The estimate is this clock minus the peer's, from the answered heartbeat
// with the lowest RTT among the last three. Before three answers there is no
// estimate. The window slides, so a clock that is set right shows up.
func TestHealthMonitor_ClockSkewKeepsTheLowestRTTSample(t *testing.T) {
	peer := &skewedPeer{ahead: 60 * time.Second, answers: []skewedAnswer{
		{delay: 60 * time.Millisecond, bias: 5 * time.Second},
		{delay: 0},
		{delay: 80 * time.Millisecond, bias: -5 * time.Second},
	}}
	m := NewHealthMonitor(nil, peer, slog.Default())
	m.ctx = context.Background()
	var reported []time.Duration
	m.OnClockSkew = func(d time.Duration) { reported = append(reported, d) }

	for i := 0; i < 2; i++ {
		require.NoError(t, m.sendHeartbeat())
		_, known := m.ClockSkew()
		require.False(t, known, "no estimate before three answers")
	}
	require.Empty(t, reported)

	require.NoError(t, m.sendHeartbeat())
	skew, known := m.ClockSkew()
	require.True(t, known)
	// This clock is 60 s behind the peer's. The slow answers are 5 s wrong.
	require.InDelta(t, float64(-60*time.Second), float64(skew), float64(50*time.Millisecond))
	require.Equal(t, []time.Duration{skew}, reported)

	peer.ahead = 0
	for i := 0; i < 3; i++ {
		require.NoError(t, m.sendHeartbeat())
	}
	skew, _ = m.ClockSkew()
	require.InDelta(t, 0, float64(skew), float64(50*time.Millisecond))
	require.Len(t, reported, 4)
}
