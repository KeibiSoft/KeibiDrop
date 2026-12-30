// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

package transport

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/fp"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/quic-go/quic-go"
)

// TestDialQUICMigratable checks that after Migrate the local address changes and the
// same stream keeps carrying bytes, with no re-dial.
func TestDialQUICMigratable(t *testing.T) {
	// quic-go's own path migration: on a Mac the lane dials through
	// Network.framework, which follows path changes by itself (engine_test.go).
	t.Setenv("KD_QUIC_ENGINE", "go")
	testkit.Run(t, func() error {
		ln := testkit.Must(QUIC().Listen("127.0.0.1:0"))
		defer ln.Close()

		go func() {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			_, _ = io.Copy(c, c)
		}()

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		mc := testkit.Must(DialQUICMigratable(ctx, ln.Addr().String()))
		defer mc.Close()

		echo := func(msg string) error {
			testkit.Must(mc.Write([]byte(msg)))
			buf := make([]byte, len(msg))
			testkit.Must(io.ReadFull(mc, buf))
			return fp.Equal("echo", string(buf), msg)
		}

		if err := echo("before-migration"); err != nil {
			return err
		}

		oldAddr, newAddr := testkit.Must2(mc.Migrate(ctx))
		if err := fp.NotEqual("local address after Migrate", newAddr.String(), oldAddr.String()); err != nil {
			return err
		}
		t.Logf("migrated %v -> %v", oldAddr, newAddr)

		return echo("after-migration") // same conn, same stream, new path
	})
}

// quic-go's untouched 100 ms starting value is no round trip: after a handshake
// it means no sample landed, as on Windows loopback. Real samples pass, 100 ms
// ones too.
func TestRTTOf_TheStartingValueIsNotAMeasurement(t *testing.T) {
	ms := func(f float64) time.Duration { return time.Duration(f * float64(time.Millisecond)) }
	for _, c := range []struct {
		name string
		st   quic.ConnectionStats
		want time.Duration
	}{
		{"no sample yet", quic.ConnectionStats{MinRTT: ms(100), LatestRTT: ms(100), SmoothedRTT: ms(100)}, belowClockRTT},
		{"loopback samples", quic.ConnectionStats{MinRTT: ms(0.05), LatestRTT: ms(0.08), SmoothedRTT: ms(0.06)}, ms(0.06)},
		{"a real 100 ms link", quic.ConnectionStats{MinRTT: ms(99.6), LatestRTT: ms(101.2), SmoothedRTT: ms(100.3)}, ms(100.3)},
		{"smoothed lands on 100 ms exactly", quic.ConnectionStats{MinRTT: ms(98), LatestRTT: ms(102), SmoothedRTT: ms(100)}, ms(100)},
	} {
		if got := rttOf(c.st); got != c.want {
			t.Errorf("%s: rttOf = %v, want %v", c.name, got, c.want)
		}
	}
	if belowClockRTT <= 0 || belowClockRTT >= 15*time.Millisecond {
		t.Fatalf("belowClockRTT %v must read as a near link: above 0, under 15 ms", belowClockRTT)
	}
}
