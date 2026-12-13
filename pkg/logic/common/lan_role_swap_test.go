// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strconv"
	"testing"
	"time"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	"github.com/stretchr/testify/require"
)

// The inbound listener keeps the role-swap hello as a peer, and a near miss
// not.
func TestPeerShaped_TheRoleSwapHello(t *testing.T) {
	require.True(t, peerShaped(session.RoleSwapHello))
	require.False(t, peerShaped([5]byte{'K', 'D', 'S', 'W', '2'}), "a near miss")
}

// requireClosedByListener reads c until the listener's close reaches it, within
// 5 s.
func requireClosedByListener(t *testing.T, c net.Conn, what string) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, err := c.Read(make([]byte, 1))
	require.Error(t, err, what)
	require.False(t, errors.Is(err, os.ErrDeadlineExceeded), "%s: still open after 5 s", what)
}

// requireNothingToAccept checks that Accept has no connection for a short
// while.
func requireNothingToAccept(t *testing.T, ln net.Listener, what string) {
	t.Helper()
	dl := ln.(deadlineListener)
	_ = dl.SetDeadline(time.Now().Add(200 * time.Millisecond))
	defer func() { _ = dl.SetDeadline(time.Time{}) }()
	c, err := ln.Accept()
	if c != nil {
		_ = c.Close()
	}
	require.ErrorIs(t, err, os.ErrDeadlineExceeded, what)
}

// A creator's role-swap dial is kept only while a joiner waits for one. Any
// other time the listener closes it at once, so the creator goes on waiting and
// no later Accept (the joiner's LAN accept, say) takes a stale one.
func TestInboundListener_KeepsARoleSwapOnlyWhileAJoinerWaits(t *testing.T) {
	ln, err := listenInbound("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	il := ln.(*inboundListener)
	dialHello := func() net.Conn {
		c, err := net.Dial("tcp", ln.Addr().String())
		require.NoError(t, err)
		_, err = c.Write(session.RoleSwapHello[:])
		require.NoError(t, err)
		return c
	}

	idle := dialHello()
	defer idle.Close()
	requireClosedByListener(t, idle, "a role swap nobody waits for")
	requireNothingToAccept(t, ln, "a role swap nobody waits for")

	il.acceptRoleSwap(true)
	wanted := dialHello()
	defer wanted.Close()
	_ = il.SetDeadline(time.Now().Add(5 * time.Second))
	got, err := ln.Accept()
	_ = il.SetDeadline(time.Time{})
	require.NoError(t, err)
	require.True(t, opensRoleSwap(got), "the waiting joiner gets the hello")
	_ = got.Close()

	late := dialHello()
	defer late.Close()
	testkit.Eventually(t, 5*time.Second, 5*time.Millisecond, func() bool {
		il.mu.Lock()
		defer il.mu.Unlock()
		return len(il.parked) == 1
	}, "the late dial is parked while the joiner waits")
	il.acceptRoleSwap(false)
	requireClosedByListener(t, late, "a role swap parked when the wait ended")
	requireNothingToAccept(t, ln, "a role swap parked when the wait ended")
}

// One of the creator's two key exchanges runs at a time and one completes: a
// second one that lands while the first runs is turned away (one prompt per
// attempt), and none runs after one completed or a decline ended the attempt.
func TestLocalKeyExchange_TheFirstToCompleteWins(t *testing.T) {
	var x localKeyExchange
	ran, err := x.tryRun(true, func() error { return errors.New("the joiner went away") })
	require.True(t, ran)
	require.Error(t, err)
	require.False(t, x.finished(), "a failed exchange decides nothing")

	inside := make(chan struct{})
	release := make(chan struct{})
	first := testkit.Go(func() error {
		_, err := x.tryRun(false, func() error { close(inside); <-release; return nil })
		return err
	})
	<-inside
	require.True(t, x.running())
	called := false
	ran, err = x.tryRun(true, func() error { called = true; return nil })
	require.False(t, ran, "a second exchange while the first decides")
	require.NoError(t, err)
	require.False(t, called, "it raises no second prompt")
	close(release)
	require.NoError(t, first())
	require.False(t, x.swapped(), "the joiner's dial won")

	ran, err = x.tryRun(true, func() error { called = true; return nil })
	require.False(t, ran)
	require.NoError(t, err)
	require.False(t, called, "the loser stores no keys and answers nothing")
	require.False(t, x.swapped())

	var y localKeyExchange
	ran, err = y.tryRun(false, func() error { return ErrRequestDeclined })
	require.True(t, ran)
	require.ErrorIs(t, err, ErrRequestDeclined)
	require.ErrorIs(t, y.endedErr(), ErrRequestDeclined, "a decline ends the attempt")
	ran, _ = y.tryRun(true, func() error { called = true; return nil })
	require.False(t, ran, "no new exchange after a decline")
}

// testAddressBook gives kd an empty address book in a temporary folder, sealed
// with a key of the test's own (no OS key store), unless it has one.
func testAddressBook(t *testing.T, kd *KeibiDrop) *identity.AddressBook {
	t.Helper()
	if kd.AddressBook == nil {
		dir := t.TempDir()
		key, err := identity.GenerateMasterKey()
		require.NoError(t, err)
		src, err := identity.NewMasterKeySource(identity.KeySourceOpts{ConfigDir: dir, ExternalMaster: key})
		require.NoError(t, err)
		ab, err := identity.LoadAddressBook(dir, src)
		require.NoError(t, err)
		kd.AddressBook = ab
	}
	return kd.AddressBook
}

// befriend makes a and b contacts of each other, as an earlier pairing leaves
// them: a contact the person picked pairs without a prompt.
func befriend(t *testing.T, a, b *KeibiDrop) {
	t.Helper()
	require.NoError(t, testAddressBook(t, a).AddContact(identity.Contact{Name: "b", Fingerprint: b.session.OwnFingerprint, Trust: identity.TrustFriend}))
	require.NoError(t, testAddressBook(t, b).AddContact(identity.Contact{Name: "a", Fingerprint: a.session.OwnFingerprint, Trust: identity.TrustFriend}))
}

// localPairLAN is localPairLANAs with two contacts: they pair without prompts.
func localPairLAN(t *testing.T, blockAlice bool) (alice, bob *KeibiDrop, stop func()) {
	t.Helper()
	return localPairLANAs(t, blockAlice, true)
}

// localPairLANAs is a local-mode creator (alice) and joiner (bob) on loopback,
// as friends or strangers. With blockAlice every dial of bob's to alice fails,
// as at a firewall that drops her inbound.
func localPairLANAs(t *testing.T, blockAlice, friends bool) (alice, bob *KeibiDrop, stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	relay, err := url.Parse("http://127.0.0.1:1") // local mode never calls it
	require.NoError(t, err)
	logger := testkit.TestLogger(t)
	aliceIn, aliceOut := freePeerPort(t, 26600, 26639), freePeerPort(t, 26640, 26679)
	bobIn, bobOut := freePeerPort(t, 26680, 26719), freePeerPort(t, 26720, 26759)
	alice, err = NewKeibiDropWithIP(ctx, logger.With("peer", "alice"), false, relay, aliceIn, aliceOut, t.TempDir(), t.TempDir(), false, false, "::1")
	require.NoError(t, err)
	bob, err = NewKeibiDropWithIP(ctx, logger.With("peer", "bob"), false, relay, bobIn, bobOut, t.TempDir(), t.TempDir(), false, false, "::1")
	require.NoError(t, err)
	alice.IsLocalMode, bob.IsLocalMode = true, true
	if friends {
		befriend(t, alice, bob)
	}
	alicePort := aliceIn
	if blockAlice {
		alicePort = freePeerPort(t, 26760, 26799)
		alice.session.DefaultInboundPort = alicePort
	}
	require.NoError(t, alice.SetPeerDirectAddress("::1:"+strconv.Itoa(bobIn)))
	require.NoError(t, bob.SetPeerDirectAddress("::1:"+strconv.Itoa(alicePort)))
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

// requirePairedLAN runs CreateRoom on alice and JoinRoom on bob, requires both
// up in local mode within bound, and a call each way on each leg.
func requirePairedLAN(t *testing.T, alice, bob *KeibiDrop, bound time.Duration) {
	t.Helper()
	aliceDone := testkit.Go(alice.CreateRoom)
	bobDone := testkit.Go(bob.JoinRoom)
	ctx, cancel := context.WithTimeout(context.Background(), bound)
	defer cancel()
	require.NoError(t, testkit.WithinCtx(ctx, "bob JoinRoom", bobDone))
	require.NoError(t, testkit.WithinCtx(ctx, "alice CreateRoom", aliceDone))
	require.Equal(t, ModeLAN, alice.ConnectionMode)
	require.Equal(t, ModeLAN, bob.ConnectionMode)
	for _, side := range []struct {
		name string
		kd   *KeibiDrop
	}{{"alice", alice}, {"bob", bob}} {
		testkit.Eventually(t, 5*time.Second, 10*time.Millisecond, func() bool { return side.kd.IsRunning() && side.kd.KDClient != nil },
			side.name)
		hctx, hcancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err := side.kd.KDClient.Heartbeat(hctx, &bindings.HeartbeatRequest{Seq: 1})
		hcancel()
		require.NoError(t, err, side.name)
	}
}

// shrinkRoleSwapEvery makes the creator's role-swap dials come sooner, for the
// test.
func shrinkRoleSwapEvery(t *testing.T) {
	testkit.Swap(t, roleSwapEvery, 100*time.Millisecond)
}

// A creator whose inbound is closed pairs in local mode: its dial to the joiner
// carries the key exchange and the two swap roles. The new creator's dial back
// fails too, and the reverse leg carries it.
func TestLAN_ACreatorBehindAClosedInboundPairsByARoleSwap(t *testing.T) {
	if testing.Short() {
		t.Skip("a LAN pair on loopback, about 6 s")
	}
	shrinkRoleSwapEvery(t)
	alice, bob, stop := localPairLAN(t, true)
	defer stop()
	requirePairedLAN(t, alice, bob, 30*time.Second)
	require.True(t, alice.session.OwnReverseLeg, "alice went on as the joiner")
	require.False(t, bob.session.OwnReverseLeg, "bob went on as the creator")
}

// A firewall that drops the joiner's dial holds it for the dial's 15 s. The
// creator's dial is taken while it hangs: the pair does not wait for it.
func TestLAN_TheRoleSwapDoesNotWaitForTheJoinersHangingDial(t *testing.T) {
	if testing.Short() {
		t.Skip("a LAN pair on loopback, about 6 s")
	}
	shrinkRoleSwapEvery(t)
	release := make(chan struct{})
	testkit.Swap(t, dialKeyExchange, func(string, *slog.Logger) (net.Conn, error) {
		<-release
		return nil, errors.New("dial held by the test")
	})
	defer close(release)
	alice, bob, stop := localPairLAN(t, true)
	defer stop()
	requirePairedLAN(t, alice, bob, 12*time.Second)
	require.True(t, alice.session.OwnReverseLeg, "alice went on as the joiner")
}

// A pair that connects as picked keeps its roles: the joiner's dial completes
// the key exchange before the creator's first role-swap dial is due.
func TestLAN_APairThatConnectsAsPickedKeepsItsRoles(t *testing.T) {
	if testing.Short() {
		t.Skip("a LAN pair on loopback, about 1 s")
	}
	alice, bob, stop := localPairLAN(t, false)
	defer stop()
	requirePairedLAN(t, alice, bob, 30*time.Second)
	require.False(t, alice.session.OwnReverseLeg, "alice stayed the creator")
	require.True(t, bob.session.OwnReverseLeg, "bob stayed the joiner")
}

// A creator that predates the role swap leaves the joiner where it was: its
// dial error, once the short wait for a role swap is over, and the creator
// waiting until it is cancelled.
func TestLAN_AnOldCreatorLeavesTheJoinerWithItsDialError(t *testing.T) {
	if testing.Short() {
		t.Skip("a failing LAN pair on loopback, about 1 s")
	}
	testkit.Swap(t, roleSwapOffer, false)
	testkit.Swap(t, roleSwapLinger, 500*time.Millisecond)
	alice, bob, stop := localPairLAN(t, true)
	defer stop()
	aliceDone := testkit.Go(alice.CreateRoom)
	began := time.Now()
	bobErr := testkit.Within(10*time.Second, "bob JoinRoom", bob.JoinRoom)
	var opErr *net.OpError
	require.ErrorAs(t, bobErr, &opErr, "the joiner's own dial error")
	require.Equal(t, "dial", opErr.Op)
	require.Less(t, time.Since(began), 5*time.Second, "the wait for a role swap is short")
	alice.CancelPendingConnect()
	require.ErrorIs(t, testkit.Within(10*time.Second, "alice CreateRoom", aliceDone), ErrConnectCancelled)
}
