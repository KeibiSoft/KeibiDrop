// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"context"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/fp"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	"github.com/KeibiSoft/KeibiDrop/pkg/transport"
)

// Cache misses ride QUIC on a far link, and TCP with QUIC as the spare on a
// near one. With no round trip known yet they ride QUIC. No lane, a relayed
// lane or the switch keeps them on TCP alone, near or far.
func TestRouteReads_ByTheRoundTrip(t *testing.T) {
	type c struct {
		name                 string
		laneUp, relayed, off bool
		rtt                  time.Duration
		want                 readRoute
	}
	const far, near = 190 * time.Millisecond, 2 * time.Millisecond
	testkit.RunTable(t, []c{
		{"far link", true, false, false, far, readsOnQUIC},
		{"at the line", true, false, false, quicReadsMinRTT, readsOnQUIC},
		{"near link", true, false, false, near, readsOnTCPSpare},
		{"no round trip yet", true, false, false, 0, readsOnQUIC},
		{"no lane", false, false, false, far, readsOnTCP},
		{"no lane, near", false, false, false, near, readsOnTCP},
		{"relayed lane", true, true, false, far, readsOnTCP},
		{"relayed lane, near", true, true, false, near, readsOnTCP},
		{"KEIBIDROP_QUIC_READS=0", true, false, true, far, readsOnTCP},
		{"KEIBIDROP_QUIC_READS=0, near", true, false, true, near, readsOnTCP},
	}, func(x c) string { return x.name }, func(t *testing.T, x c) error {
		return fp.Equal("route", routeReads(x.laneUp, x.relayed, x.off, x.rtt), x.want)
	})
}

// Until the first heartbeat answers, the QUIC lane's handshake estimate is the
// session's round trip, so the first misses of a loopback or LAN session
// already ride TCP.
func TestLinkRTT_TheLaneHandshakeStandsInUntilAHeartbeat(t *testing.T) {
	testkit.Run(t, func() error {
		ln := testkit.Must(transport.QUIC().Listen("127.0.0.1:0"))
		defer ln.Close()
		go func() {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			_, _ = io.Copy(io.Discard, c)
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		mc := testkit.Must(transport.DialQUICMigratable(ctx, ln.Addr().String()))
		defer mc.Close()

		kd := &KeibiDrop{}
		if err := fp.Equal("round trip with no lane and no monitor", kd.linkRTT(), time.Duration(0)); err != nil {
			return err
		}
		kd.quicControlMig = mc
		// A monitor that has not had an answer yet does not hide the lane.
		kd.HealthMonitor = session.NewHealthMonitor(nil, nil, testkit.DiscardLogger())
		rtt := kd.linkRTT()
		if rtt <= 0 || rtt >= quicReadsMinRTT {
			return fmt.Errorf("round trip on the loopback before a heartbeat = %v, want above 0 and under %v", rtt, quicReadsMinRTT)
		}
		return fp.Equal("route of the first misses of a loopback session", routeReads(true, false, false, rtt), readsOnTCPSpare)
	})
}
