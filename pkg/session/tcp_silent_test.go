// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: A TCP leg that received nothing while its heartbeat failed, with
// ABOUTME: another lane to the friend answering, is a dead path; a busy leg is not.

package session

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	kbc "github.com/KeibiSoft/KeibiDrop/pkg/crypto"
)

// waitingHeartbeatClient fails every heartbeat after running during: what the
// leg receives while the heartbeat waits for its reply.
type waitingHeartbeatClient struct {
	bindings.KeibiServiceClient
	during func(ctx context.Context)
}

func (c *waitingHeartbeatClient) Heartbeat(ctx context.Context, _ *bindings.HeartbeatRequest, _ ...grpc.CallOption) (*bindings.HeartbeatResponse, error) {
	if c.during != nil {
		c.during(ctx)
	}
	return nil, errors.New("heartbeat timed out")
}

// silentMonitor watches an outbound leg whose heartbeats fail. far is the
// friend's end of the leg, sealed with the same key.
func silentMonitor(t *testing.T, otherAlive bool) (m *HealthMonitor, hb *waitingHeartbeatClient, out, far *SecureConn, fired *int) {
	near, farConn := net.Pipe()
	t.Cleanup(func() { _ = near.Close(); _ = farConn.Close() })
	key := testkit.RandBytes(t, 32)
	out = NewSecureConn(near, key, kbc.CipherChaCha20, NoncePrefixOutbound)
	far = NewSecureConn(farConn, key, kbc.CipherChaCha20, NoncePrefixInbound)
	hb = &waitingHeartbeatClient{}
	m = NewHealthMonitor(nil, hb, testkit.DiscardLogger())
	m.outbound = out
	m.ctx = context.Background()
	m.health.Store(int32(HealthHealthy)) // as Start sets it
	fired = new(int)
	m.OtherLaneAlive = func(context.Context, time.Time) bool { return otherAlive }
	m.OnTCPSilent = func() { *fired++ }
	return m, hb, out, far, fired
}

// receive delivers one message on out from far, through the counted path.
func receive(t *testing.T, out, far *SecureConn) {
	go func() { _ = far.WriteMessage([]byte("bulk data")) }()
	_, err := out.Read(make([]byte, 64)) // the counted path gRPC reads through
	require.NoError(t, err)
}

// A failed heartbeat on a leg that received nothing, with the other lane
// answering, is a loss at once. Before, it took four misses, and a fetch in
// flight deferred the verdict three more times.
func TestHealthMonitor_SilentTCPWithTheOtherLaneUpIsALoss(t *testing.T) {
	m, _, _, _, fired := silentMonitor(t, true)
	m.tick()
	require.Equal(t, 1, *fired)
	require.Equal(t, HealthDisconnected, m.Health())
	m.tick()
	require.Equal(t, 1, *fired, "given once; the failure count goes on")
}

// A leg that received bytes while its heartbeat waited is busy, not dead: a
// heartbeat behind bulk data keeps the normal count.
func TestHealthMonitor_BusyTCPIsNotSilent(t *testing.T) {
	m, hb, out, far, fired := silentMonitor(t, true)
	hb.during = func(context.Context) { receive(t, out, far) }
	m.tick()
	require.Zero(t, *fired)
	require.Equal(t, HealthDegraded, m.Health())
}

// slowly passes the friend's frames on in pieces, as a thin line does.
type slowly struct {
	net.Conn
	pause time.Duration
}

func (s slowly) Write(p []byte) (n int, err error) {
	for len(p) > 0 && err == nil {
		time.Sleep(s.pause)
		var k int
		k, err = s.Conn.Write(p[:min(len(p), 4096)])
		n, p = n+k, p[k:]
	}
	return n, err
}

// One sealed frame can be 4 MiB, and on a thin line it takes seconds to come in.
// A leg in the middle of one is busy. Before, only whole frames counted, so every
// read over a line of 20 Mbit/s could end the session (2026-12-28).
func TestHealthMonitor_ALegInTheMiddleOfALargeFrameIsNotSilent(t *testing.T) {
	for _, tc := range []struct {
		name  string
		check func(t *testing.T, m *HealthMonitor, hb *waitingHeartbeatClient, fired *int)
	}{
		{"at the early mark", func(t *testing.T, m *HealthMonitor, hb *waitingHeartbeatClient, fired *int) {
			m.Timeout = 400 * time.Millisecond
			require.False(t, earlyRun(t, m, hb, fired, nil))
		}},
		{"when the heartbeat times out", func(t *testing.T, m *HealthMonitor, hb *waitingHeartbeatClient, fired *int) {
			m.Timeout = 300 * time.Millisecond
			hb.during = func(ctx context.Context) { <-ctx.Done() }
			m.tick()
			require.Zero(t, *fired)
			testkit.Eventually(t, time.Second, 5*time.Millisecond, func() bool { return !m.Unanswered() }, "the status line to drop the word that the friend does not answer")
		}},
		{"a pull that moves", func(t *testing.T, m *HealthMonitor, hb *waitingHeartbeatClient, _ *int) {
			m.TransferStarted()
			m.tick()
			time.Sleep(50 * time.Millisecond)
			hb.during = func(context.Context) { t.Error("a heartbeat went out behind bulk data that moves") }
			m.tick()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, hb, out, far, fired := silentMonitor(t, true)
			far.w.w = slowly{far.conn, 5 * time.Millisecond}
			go func() { _ = far.WriteMessage(make([]byte, 1<<20)) }() // longer than the test
			go func() { _, _ = out.Read(make([]byte, 64)) }()
			tc.check(t, m, hb, fired)
		})
	}
}

// Bytes that came before the heartbeat, as the last of the bulk data before a
// link goes quiet, do not hide the silence that follows. Before, the window
// began at the previous tick, and only the second failed heartbeat counted.
func TestHealthMonitor_BytesBeforeTheHeartbeatDoNotHideASilentLeg(t *testing.T) {
	m, _, out, far, fired := silentMonitor(t, true)
	receive(t, out, far)
	m.tick()
	require.Equal(t, 1, *fired)
}

// A heartbeat in flight at the loss saw the last bytes in its first part; the
// last part decides, so the first failed heartbeat counts. Before, the verdict
// came one heartbeat later, about 10 s after the loss on the real link.
func TestHealthMonitor_LastPartOfTheHeartbeatDecides(t *testing.T) {
	m, hb, out, far, fired := silentMonitor(t, true)
	m.Timeout = 300 * time.Millisecond
	hb.during = func(ctx context.Context) {
		receive(t, out, far) // the last bulk bytes before the loss
		<-ctx.Done()         // then nothing until the heartbeat times out
	}
	m.tick()
	require.Equal(t, 1, *fired)
}

// With no other lane answering, a silent leg may be a friend that is gone: the
// normal count decides.
func TestHealthMonitor_SilentTCPWithTheOtherLaneDownWaits(t *testing.T) {
	m, _, _, _, fired := silentMonitor(t, false)
	m.tick()
	require.Zero(t, *fired)
	require.Equal(t, HealthDegraded, m.Health())
}

// earlyRun ticks m once with the early mark at 50 ms, and reports whether the
// silent verdict came while the heartbeat still waited.
func earlyRun(t *testing.T, m *HealthMonitor, hb *waitingHeartbeatClient, fired *int, before func()) bool {
	prev := tcpEarlyQuiet.Load()
	tcpEarlyQuiet.Store(50 * time.Millisecond)
	t.Cleanup(func() { tcpEarlyQuiet.Store(prev) })
	called := make(chan struct{})
	m.OnTCPSilent = func() { *fired++; close(called) }
	early := make(chan bool, 1)
	hb.during = func(ctx context.Context) {
		if before != nil {
			before()
		}
		select {
		case <-called:
			early <- true
		case <-ctx.Done():
			early <- false
		}
	}
	m.tick()
	return <-early
}

// A heartbeat that heard nothing at all by the early mark gives the verdict
// then. Before, the verdict waited for its timeout, 5 s.
func TestHealthMonitor_SilentLegIsCalledBeforeTheHeartbeatTimesOut(t *testing.T) {
	m, hb, _, _, fired := silentMonitor(t, true)
	m.Timeout = 5 * time.Second
	require.True(t, earlyRun(t, m, hb, fired, nil), "the verdict waited for the heartbeat to time out")
	require.Equal(t, 1, *fired)
}

// A leg that received bytes after the heartbeat began is alive: no early
// verdict, whatever the heartbeat does later.
func TestHealthMonitor_LegThatHeardBytesIsNotCalledEarly(t *testing.T) {
	m, hb, out, far, fired := silentMonitor(t, true)
	m.Timeout = 400 * time.Millisecond
	require.False(t, earlyRun(t, m, hb, fired, func() { receive(t, out, far) }), "an early verdict on a leg that heard bytes")
}

// A friend that froze answered on every lane until it froze. An answer on the
// other lane from before this heartbeat began says nothing about now. Before,
// the fast verdict took such a friend for a dead TCP path and tore the session
// down 2 to 3 s into the freeze, so a big read failed with an I/O error even
// when the friend froze for only 10 s. The count decides instead.
func TestHealthMonitor_AnAnswerFromBeforeTheHeartbeatIsNoProof(t *testing.T) {
	m, _, _, _, fired := silentMonitor(t, true)
	var lastAnswer atomic.Int64
	lastAnswer.Store(time.Now().UnixNano()) // the other lane answered, then the friend froze
	m.OtherLaneAlive = func(_ context.Context, since time.Time) bool { return lastAnswer.Load() > since.UnixNano() }
	m.tick()
	require.Zero(t, *fired, "no answer on the other lane since the heartbeat began")
	require.Equal(t, HealthDegraded, m.Health(), "the normal count goes on")
}

// An answer on the other lane while this heartbeat waited proves the friend is
// there: the TCP path alone is dead, and the verdict comes at once.
func TestHealthMonitor_AnAnswerDuringTheHeartbeatIsProof(t *testing.T) {
	m, hb, _, _, fired := silentMonitor(t, true)
	var lastAnswer atomic.Int64
	m.OtherLaneAlive = func(_ context.Context, since time.Time) bool { return lastAnswer.Load() > since.UnixNano() }
	hb.during = func(context.Context) { lastAnswer.Store(time.Now().UnixNano()) }
	m.tick()
	require.Equal(t, 1, *fired)
}

// The early mark asks the same question: a frozen friend's last answer on the
// other lane, from before the heartbeat began, gives no early verdict either.
func TestHealthMonitor_NoEarlyVerdictOnAnAnswerFromBefore(t *testing.T) {
	m, hb, _, _, fired := silentMonitor(t, true)
	m.Timeout = 400 * time.Millisecond
	var lastAnswer atomic.Int64
	lastAnswer.Store(time.Now().UnixNano())
	m.OtherLaneAlive = func(_ context.Context, since time.Time) bool { return lastAnswer.Load() > since.UnixNano() }
	require.False(t, earlyRun(t, m, hb, fired, nil), "an early verdict on an answer from before the heartbeat")
}

// The other lane takes a round trip to answer, and more on a full line. A leg
// that hears bytes meanwhile is not silent any more.
func TestHealthMonitor_BytesWhileTheOtherLaneIsAskedEndTheSilence(t *testing.T) {
	m, _, out, far, fired := silentMonitor(t, true)
	m.OtherLaneAlive = func(context.Context, time.Time) bool { receive(t, out, far); return true }
	m.tick()
	require.Zero(t, *fired)
	require.Equal(t, HealthDegraded, m.Health(), "the normal count goes on")
}

// The early verdict asks the other lane while the heartbeat waits. A frozen
// friend answers nothing there either: the question ends with the heartbeat,
// the monitor never waits on it, and the count decides.
func TestHealthMonitor_TheQuestionEndsWithTheHeartbeat(t *testing.T) {
	m, hb, _, _, fired := silentMonitor(t, true)
	m.Timeout = 300 * time.Millisecond
	hb.during = func(ctx context.Context) { <-ctx.Done() } // no reply until the heartbeat times out
	prev := tcpEarlyQuiet.Load()
	tcpEarlyQuiet.Store(50 * time.Millisecond)
	t.Cleanup(func() { tcpEarlyQuiet.Store(prev) })
	ended := make(chan struct{}, 2)
	m.OtherLaneAlive = func(ctx context.Context, _ time.Time) bool {
		<-ctx.Done() // a frozen friend answers nothing
		ended <- struct{}{}
		return false
	}
	ticked := make(chan struct{})
	go func() { m.tick(); close(ticked) }()
	for _, waited := range []chan struct{}{ticked, ended, ended} {
		select {
		case <-waited:
		case <-time.After(3 * time.Second):
			t.Fatal("a question to the other lane outlived the heartbeat it judges")
		}
	}
	require.Zero(t, *fired)
	require.Equal(t, HealthDegraded, m.Health())
}
