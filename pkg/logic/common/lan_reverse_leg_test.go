// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"context"
	"encoding/binary"
	"net"
	"net/url"
	"strconv"
	"testing"
	"time"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/internal/fp"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	"github.com/KeibiSoft/KeibiDrop/pkg/tokens"
	"github.com/stretchr/testify/require"
)

// The inbound listener keeps the reverse-leg hello as a peer, and still tells a
// handshake, the key exchange, the bridge's funded preamble and probes apart.
func TestPeerShaped_TheReverseLegHello(t *testing.T) {
	require.True(t, peerShaped(session.ReverseLegHello))
	var hs [5]byte
	binary.BigEndian.PutUint32(hs[:4], 300)
	hs[4] = '{'
	require.True(t, peerShaped(hs), "a handshake")
	require.True(t, peerShaped([5]byte{'{', '"', 'p', 'u', 'b'}), "the key exchange")
	var pay [5]byte
	copy(pay[:], tokens.PayPreamble([32]byte{1}, [32]byte{2}))
	require.False(t, peerShaped(pay), "the bridge's funded preamble")
	require.False(t, peerShaped([5]byte{'K', 0x9c, 0x01, 0x7f, 0x33}), "a plain bridge token that starts with K")
	require.False(t, peerShaped([5]byte{'K', 'D', 'R', 'L', '2'}), "a near miss")
	require.False(t, peerShaped([5]byte{'G', 'E', 'T', ' ', '/'}), "an HTTP probe")
}

// The creator's reverse-leg accept takes the connection that opens with the
// hello, and no handshake or key exchange.
func TestOpensReverseLeg(t *testing.T) {
	type headCase struct {
		name string
		head []byte
		want bool
	}
	cases := []headCase{
		{"the hello", session.ReverseLegHello[:], true},
		{"a handshake", []byte{0, 0, 1, 44, '{'}, false},
		{"the key exchange", []byte(`{"pub`), false},
	}
	testkit.RunTable(t, cases, func(c headCase) string { return c.name }, func(_ *testing.T, tc headCase) error {
		a, b := net.Pipe()
		defer a.Close()
		defer b.Close()
		go func() { _, _ = a.Write(tc.head) }()
		return fp.Equal(tc.name, opensReverseLeg(b, time.Now().Add(time.Second)), tc.want)
	})
}

// A silent connection (a scanner) is given only the time left on the accept's
// deadline, so it cannot stretch the creator's wait past reverseLegWait.
func TestOpensReverseLeg_ASilentConnStopsAtTheDeadline(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	began := time.Now()
	require.False(t, opensReverseLeg(b, began.Add(100*time.Millisecond)))
	require.Less(t, time.Since(began), 2*time.Second, "the read stops at the deadline it was given")
}

// freePeerPort returns a port in from..to (inside the peer range) that nothing
// listens on now.
func freePeerPort(t *testing.T, from, to int) int {
	t.Helper()
	for p := from; p <= to; p++ {
		l, err := net.Listen("tcp", net.JoinHostPort("", strconv.Itoa(p)))
		if err == nil {
			_ = l.Close()
			return p
		}
	}
	t.Fatalf("no free port in %d-%d", from, to)
	return 0
}

// localPairBlockedJoiner is a local-mode creator (alice) and joiner (bob) on
// loopback. Alice's dial back to bob fails, as at a firewall that drops his
// inbound.
func localPairBlockedJoiner(t *testing.T) (alice, bob *KeibiDrop, stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	relay, err := url.Parse("http://127.0.0.1:1") // local mode never calls it
	require.NoError(t, err)
	logger := testkit.TestLogger(t)
	aliceIn, aliceOut := freePeerPort(t, 26800, 26839), freePeerPort(t, 26840, 26879)
	bobIn, bobOut := freePeerPort(t, 26880, 26919), freePeerPort(t, 26920, 26959)
	dead := freePeerPort(t, 26960, 26999)
	alice, err = NewKeibiDropWithIP(ctx, logger.With("peer", "alice"), false, relay, aliceIn, aliceOut, t.TempDir(), t.TempDir(), false, false, "::1")
	require.NoError(t, err)
	bob, err = NewKeibiDropWithIP(ctx, logger.With("peer", "bob"), false, relay, bobIn, bobOut, t.TempDir(), t.TempDir(), false, false, "::1")
	require.NoError(t, err)
	alice.IsLocalMode, bob.IsLocalMode = true, true
	befriend(t, alice, bob)
	bob.session.DefaultInboundPort = dead
	require.NoError(t, alice.SetPeerDirectAddress("::1:"+strconv.Itoa(dead)))
	require.NoError(t, bob.SetPeerDirectAddress("::1:"+strconv.Itoa(aliceIn)))
	peers := []*KeibiDrop{alice, bob}
	runs := testkit.GoN(len(peers), func(i int) error { peers[i].Run(); return nil })
	return alice, bob, func() {
		alice.StopConnectionResilience()
		bob.StopConnectionResilience()
		alice.Shutdown()
		bob.Shutdown()
		cancel()
		_ = testkit.Within(5*time.Second, "peer Run goroutines", runs)
	}
}

// A joiner whose inbound is closed pairs in local mode: the creator's dial back
// fails, the joiner dials once more, and the creator takes that connection as
// its outbound leg.
func TestLAN_AJoinerBehindAClosedInboundPairsOnAReverseLeg(t *testing.T) {
	if testing.Short() {
		t.Skip("a LAN pair on loopback, about 6 s")
	}
	alice, bob, stop := localPairBlockedJoiner(t)
	defer stop()
	aliceDone := testkit.Go(alice.CreateRoom)
	bobDone := testkit.Go(bob.JoinRoom)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	require.NoError(t, testkit.WithinCtx(ctx, "bob JoinRoom", bobDone))
	require.NoError(t, testkit.WithinCtx(ctx, "alice CreateRoom", aliceDone))
	require.Equal(t, ModeLAN, alice.ConnectionMode)
	require.Equal(t, ModeLAN, bob.ConnectionMode)

	// A call each way on each leg: alice's outbound is the reverse leg, bob's
	// is his LAN dial.
	for _, side := range []struct {
		name string
		kd   *KeibiDrop
	}{{"alice over the reverse leg", alice}, {"bob over his LAN dial", bob}} {
		testkit.Eventually(t, 5*time.Second, 10*time.Millisecond, func() bool { return side.kd.IsRunning() && side.kd.KDClient != nil },
			side.name)
		hctx, hcancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err := side.kd.KDClient.Heartbeat(hctx, &bindings.HeartbeatRequest{Seq: 1})
		hcancel()
		require.NoError(t, err, side.name)
	}
}

// A creator that predates the reverse leg leaves the blocked joiner where it
// was: the joiner's second dial gets no handshake, and the joiner fails with
// the same message as before, in bounded time.
func TestLAN_AnOldCreatorEndsTheBlockedJoinerAsBefore(t *testing.T) {
	if testing.Short() {
		t.Skip("a failing LAN pair on loopback, about 25 s")
	}
	testkit.Swap(t, reverseLegAccept, false)
	testkit.Swap(t, reverseLegWait, 2*time.Second)
	alice, bob, stop := localPairBlockedJoiner(t)
	defer stop()
	aliceDone := testkit.Go(alice.CreateRoom)
	bobDone := testkit.Go(bob.JoinRoom)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	bobErr := testkit.WithinCtx(ctx, "bob JoinRoom", bobDone)
	require.Error(t, bobErr)
	require.Contains(t, bobErr.Error(), "inbound accept timed out and no bridge configured")
	require.Error(t, testkit.WithinCtx(ctx, "alice CreateRoom", aliceDone), "the creator's dial back failed")
}
