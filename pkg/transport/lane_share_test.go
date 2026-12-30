// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: Lanes on one QUIC connection: OpenLane adds a stream the listener takes
// ABOUTME: as a lane of its own, and the connection closes with its last lane only.

package transport

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

// laneEcho serves every accepted lane by copying its bytes back, and sends each
// accepted lane on lanes.
func laneEcho(t *testing.T, ln net.Listener, accepted *atomic.Int32, lanes chan<- net.Conn) {
	t.Helper()
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			if lanes != nil {
				lanes <- c
			}
			go func() { _, _ = io.Copy(c, c) }()
		}
	}()
}

// laneRoundTrip sends msg on c and reads it back within 5 s.
func laneRoundTrip(c net.Conn, msg string) error {
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	defer func() { _ = c.SetDeadline(time.Time{}) }()
	if _, err := c.Write([]byte(msg)); err != nil {
		return err
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(c, buf); err != nil {
		return err
	}
	if string(buf) != msg {
		return errors.New("echo mismatch: " + string(buf))
	}
	return nil
}

func dialLane(t *testing.T, addr string) *MigratableConn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	mc, err := DialQUICMigratable(ctx, addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = mc.Close() })
	return mc
}

// A second lane rides the first lane's connection: the same local socket, two
// lanes at the listener. Closing the first lane, twice, leaves the second
// working. Closing the last lane closes the connection.
func TestOpenLane_SharesTheConnectionUntilTheLastLaneCloses(t *testing.T) {
	t.Setenv("KD_QUIC_ENGINE", "go") // Network.framework carries one lane per connection.
	ln, err := QUIC().Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var accepted atomic.Int32
	laneEcho(t, ln, &accepted, nil)

	first := dialLane(t, ln.Addr().String())
	if err := laneRoundTrip(first, "first lane"); err != nil {
		t.Fatalf("first lane: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	second, err := first.OpenLane(ctx)
	if err != nil {
		t.Fatalf("OpenLane: %v", err)
	}
	if err := laneRoundTrip(second, "second lane"); err != nil {
		t.Fatalf("second lane, the listener takes every stream: %v", err)
	}
	if got := accepted.Load(); got != 2 {
		t.Fatalf("listener accepted %d lanes, want 2", got)
	}
	if a, b := first.LocalAddr().String(), second.LocalAddr().String(); a != b {
		t.Fatalf("second lane on socket %s, the first on %s: not one connection", b, a)
	}
	if !second.Reaches(ln.Addr().String()) {
		t.Fatal("the second lane reaches the listener's address")
	}

	_ = first.Close()
	_ = first.Close() // One lane, one release.
	if err := laneRoundTrip(second, "after the first lane closed"); err != nil {
		t.Fatalf("closing the first lane closed the connection: %v", err)
	}

	_ = second.Close()
	if _, err := second.OpenLane(ctx); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("OpenLane after the last lane closed: %v, want net.ErrClosed", err)
	}
	connEnds(t, second, "the dialer closed its last lane")
}

// connEnds fails unless the QUIC connection under mc ends within 5 s. A lane's
// own close only resets its stream.
func connEnds(t *testing.T, mc *MigratableConn, why string) {
	t.Helper()
	select {
	case <-mc.qconn.Context().Done():
	case <-time.After(5 * time.Second):
		t.Fatalf("the QUIC connection is still up after %s", why)
	}
}

// The accepting side counts lanes too: it closing one of two lanes leaves the
// other up, and closing the last one closes the connection, as a single lane's
// close always did.
func TestQUICListener_ClosesTheConnectionWithItsLastLane(t *testing.T) {
	t.Setenv("KD_QUIC_ENGINE", "go")
	ln, err := QUIC().Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var accepted atomic.Int32
	lanes := make(chan net.Conn, 2)
	laneEcho(t, ln, &accepted, lanes)

	first := dialLane(t, ln.Addr().String())
	if err := laneRoundTrip(first, "one"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	second, err := first.OpenLane(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := laneRoundTrip(second, "two"); err != nil {
		t.Fatal(err)
	}
	acceptedFirst, acceptedSecond := <-lanes, <-lanes

	_ = acceptedFirst.Close()
	if err := laneRoundTrip(second, "still up"); err != nil {
		t.Fatalf("the listener closed the connection with one lane left: %v", err)
	}
	select {
	case <-second.qconn.Context().Done():
		t.Fatal("the listener closed the connection with one lane left")
	default:
	}
	_ = acceptedSecond.Close()
	connEnds(t, second, "the listener closed its last lane")
}

// A lane opened on a warm connection takes its first on-demand fetch in one
// stream window. With 1 MiB, a 2 MiB fetch waited one more round trip for a
// window update (cold-lane bench: 2.3 round trips, not 1.5). The connection
// window stays at 1 MiB, which bounds what a new connection can make this side
// buffer before anything authenticated it.
func TestQUICConfig_ANewLaneTakesAFetchInOneWindow(t *testing.T) {
	const probeFetch = 2 << 20 // filesystem.ProbeFetch, the on-demand fetch unit
	const framing = 64 << 10   // SecureConn frames, HTTP/2 and gRPC headers
	c := quicConfig()
	if c.InitialStreamReceiveWindow < probeFetch+framing {
		t.Fatalf("InitialStreamReceiveWindow = %d: a 2 MiB fetch on a new lane waits for a window update", c.InitialStreamReceiveWindow)
	}
	if c.InitialConnectionReceiveWindow != 1<<20 {
		t.Fatalf("InitialConnectionReceiveWindow = %d: it bounds what an unauthenticated connection buffers; keep 1 MiB", c.InitialConnectionReceiveWindow)
	}
}
