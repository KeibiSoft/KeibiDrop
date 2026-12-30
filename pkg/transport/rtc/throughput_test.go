// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: A measurement, opt-in: one WebRTC leg on the loopback carries N MiB
// ABOUTME: one way and logs the rate, with the SCTP knobs the environment sets.

//go:build !js && !android && !ios

package rtc

import (
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
)

// TestLoopbackThroughput runs with KD_RTC_BENCH=<MiB>; KD_RTC_SCTP_RECV_BYTES
// and KD_RTC_SCTP_ZERO_CHECKSUM=1 set the knobs under test.
func TestLoopbackThroughput(t *testing.T) {
	mib, _ := strconv.Atoi(os.Getenv("KD_RTC_BENCH"))
	if mib <= 0 {
		t.Skip("set KD_RTC_BENCH=<MiB> to measure")
	}
	relay := newRelayStub(500 * time.Millisecond)
	defer relay.Close()
	a, b := pairOnLoopback(t, relay)
	defer a.Close()
	defer b.Close()
	chunk := testkit.RandBytes(t, 64<<10)
	total := int64(mib) << 20
	done := testkit.Go(func() error {
		buf := make([]byte, 256<<10)
		var got int64
		for got < total {
			n, err := b.In.Read(buf)
			got += int64(n)
			if err != nil {
				return err
			}
		}
		return nil
	})
	start := time.Now()
	for sent := int64(0); sent < total; sent += int64(len(chunk)) {
		if _, err := a.Out.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	if err := done(); err != nil {
		t.Fatal(err)
	}
	el := time.Since(start)
	t.Logf("loopback %d MiB one way in %.2f s: %.1f MiB/s (zero checksum %q, receive buffer %q)", mib, el.Seconds(),
		float64(mib)/el.Seconds(), os.Getenv("KD_RTC_SCTP_ZERO_CHECKSUM"), os.Getenv("KD_RTC_SCTP_RECV_BYTES"))
}
