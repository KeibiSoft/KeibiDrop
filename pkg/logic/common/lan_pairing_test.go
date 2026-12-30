// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"context"
	"net"
	"strconv"
	"testing"
	"time"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	"github.com/stretchr/testify/require"
)

// strangersLAN is a creator (alice) and a joiner (bob) that picked each other
// on the nearby list and are not contacts: first contact. Each has an empty
// address book, where a pairing both people accepted lands.
func strangersLAN(t *testing.T, blockAlice bool) (alice, bob *KeibiDrop, stop func()) {
	t.Helper()
	alice, bob, stop = localPairLANAs(t, blockAlice, false)
	testAddressBook(t, alice)
	testAddressBook(t, bob)
	return alice, bob, stop
}

// waitRequest waits for the one request pending on kd and returns it.
func waitRequest(t *testing.T, kd *KeibiDrop, what string) Request {
	t.Helper()
	var r Request
	testkit.Eventually(t, 15*time.Second, 5*time.Millisecond, func() bool {
		reqs := kd.Requests()
		if len(reqs) != 1 {
			return false
		}
		r = reqs[0]
		return true
	}, what)
	return r
}

// startPair starts alice's create and bob's join.
func startPair(alice, bob *KeibiDrop) (aliceDone, bobDone func() error) {
	return testkit.Go(alice.CreateRoom), testkit.Go(bob.JoinRoom)
}

// requireUpLAN requires both connects to have ended well, in local mode, with a
// call each way on each leg.
func requireUpLAN(t *testing.T, alice, bob *KeibiDrop, aliceDone, bobDone func() error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	require.NoError(t, testkit.WithinCtx(ctx, "bob JoinRoom", bobDone))
	require.NoError(t, testkit.WithinCtx(ctx, "alice CreateRoom", aliceDone))
	for _, kd := range []*KeibiDrop{alice, bob} {
		require.Equal(t, ModeLAN, kd.ConnectionMode)
		testkit.Eventually(t, 5*time.Second, 10*time.Millisecond, func() bool { return kd.IsRunning() && kd.KDClient != nil },
			"the session and its client are up")
		hctx, hcancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err := kd.KDClient.Heartbeat(hctx, &bindings.HeartbeatRequest{Seq: 1})
		hcancel()
		require.NoError(t, err)
	}
}

// Two strangers picked each other on the nearby list. Both people get a prompt
// at once with both devices' safety words, and once both accept, each saves the
// other as a contact.
func TestLANPairing_PickedStrangersBothPromptAtOnceWithBothWords(t *testing.T) {
	if testing.Short() {
		t.Skip("a LAN pair on loopback, about 1 s")
	}
	alice, bob, stop := strangersLAN(t, false)
	defer stop()
	aliceFP, bobFP := alice.session.OwnFingerprint, bob.session.OwnFingerprint
	aliceDone, bobDone := startPair(alice, bob)

	ra := waitRequest(t, alice, "alice prompts for bob")
	rb := waitRequest(t, bob, "bob prompts for alice while alice's prompt is up")
	require.Equal(t, bobFP, ra.Fingerprint)
	require.Equal(t, SafetyWordsString(bobFP), ra.SafetyWords, "alice sees bob's words")
	require.Equal(t, SafetyWordsString(aliceFP), ra.OwnSafetyWords, "and her own")
	require.Equal(t, aliceFP, rb.Fingerprint)
	require.Equal(t, SafetyWordsString(aliceFP), rb.SafetyWords, "bob sees alice's words")
	require.Equal(t, SafetyWordsString(bobFP), rb.OwnSafetyWords, "and his own")
	require.Equal(t, requestFromLAN, ra.Source)
	require.Equal(t, requestFromLAN, rb.Source)

	require.NoError(t, alice.AcceptRequest(bobFP))
	require.NoError(t, bob.AcceptRequest(aliceFP))
	requireUpLAN(t, alice, bob, aliceDone, bobDone)

	c := alice.AddressBook.Lookup(bobFP)
	require.NotNil(t, c, "alice saved bob once both accepted")
	require.Equal(t, identity.TrustFriend, c.Trust)
	require.NotNil(t, bob.AddressBook.Lookup(aliceFP), "bob saved alice")
}

// The joiner prompts on the role-swap path as well: the creator's inbound is
// closed, the key exchange runs on the creator's dial, and both people still
// decide, both prompts up at once.
func TestLANPairing_TheJoinerPromptsOnTheRoleSwapPathToo(t *testing.T) {
	if testing.Short() {
		t.Skip("a LAN pair on loopback, about 2 s")
	}
	shrinkRoleSwapEvery(t)
	alice, bob, stop := strangersLAN(t, true)
	defer stop()
	aliceDone, bobDone := startPair(alice, bob)
	ra := waitRequest(t, alice, "alice prompts on her own dial to bob")
	rb := waitRequest(t, bob, "bob prompts on the creator's dial")
	require.NoError(t, alice.AcceptRequest(ra.Fingerprint))
	require.NoError(t, bob.AcceptRequest(rb.Fingerprint))
	requireUpLAN(t, alice, bob, aliceDone, bobDone)
	require.True(t, alice.session.OwnReverseLeg, "alice went on as the joiner")
}

// Contacts the person picked pair silently on both sides: nobody answers
// anything here, and no request is raised.
func TestLANPairing_PickedContactsPairWithoutPrompts(t *testing.T) {
	if testing.Short() {
		t.Skip("a LAN pair on loopback, about 1 s")
	}
	alice, bob, stop := localPairLAN(t, false)
	defer stop()
	aliceDone, bobDone := startPair(alice, bob)
	requireUpLAN(t, alice, bob, aliceDone, bobDone)
	require.Empty(t, alice.Requests())
	require.Empty(t, bob.Requests())
}

// A decline on either side ends the pairing on both: the side that declined
// with ErrRequestDeclined, the other with session.ErrPeerDeclined and its own
// prompt taken down. Nothing is saved as a contact.
func TestLANPairing_ADeclineOnEitherSideEndsBoth(t *testing.T) {
	if testing.Short() {
		t.Skip("two LAN pairs on loopback, about 2 s")
	}
	type declineCase struct {
		name        string
		creatorSays bool // which side declines: the creator (alice), else the joiner (bob)
	}
	cases := []declineCase{{"the creator declines", true}, {"the joiner declines", false}}
	testkit.RunTable(t, cases, func(c declineCase) string { return c.name }, func(t *testing.T, tc declineCase) error {
		alice, bob, stop := strangersLAN(t, false)
		defer stop()
		aliceFP, bobFP := alice.session.OwnFingerprint, bob.session.OwnFingerprint
		aliceDone, bobDone := startPair(alice, bob)
		waitRequest(t, alice, "alice prompts")
		waitRequest(t, bob, "bob prompts")
		decliner, other := alice, bob
		declinerDone, otherDone := aliceDone, bobDone
		if !tc.creatorSays {
			decliner, other = bob, alice
			declinerDone, otherDone = bobDone, aliceDone
		}
		require.NoError(t, decliner.DeclineRequest(""))
		require.ErrorIs(t, testkit.Within(15*time.Second, "the decliner's connect", declinerDone), ErrRequestDeclined)
		require.ErrorIs(t, testkit.Within(15*time.Second, "the other's connect", otherDone), session.ErrPeerDeclined)
		require.Empty(t, other.Requests(), "the other side's prompt is taken down")
		require.Nil(t, alice.AddressBook.Lookup(bobFP), "a decline saves nothing")
		require.Nil(t, bob.AddressBook.Lookup(aliceFP), "a decline saves nothing")
		return nil
	})
}

// A second key exchange that reaches the creator while the first waits for the
// people raises no second request. It waits parked and is dropped after the
// attempt.
func TestLANPairing_ASecondKeyExchangeDuringTheDecisionRaisesNoSecondPrompt(t *testing.T) {
	if testing.Short() {
		t.Skip("a LAN pair on loopback, about 1 s")
	}
	alice, bob, stop := strangersLAN(t, false)
	defer stop()
	bobFP := bob.session.OwnFingerprint
	aliceDone, bobDone := startPair(alice, bob)
	waitRequest(t, alice, "alice prompts for bob")
	waitRequest(t, bob, "bob prompts for alice")

	third, err := session.InitSession(testkit.TestLogger(t), 0, 0)
	require.NoError(t, err)
	third.ExpectedPeerFingerprint = "TOFU"
	c, err := net.Dial("tcp", net.JoinHostPort("::1", strconv.Itoa(alice.InboundPort())))
	require.NoError(t, err)
	defer c.Close()
	require.NoError(t, c.SetDeadline(time.Now().Add(500*time.Millisecond)))
	_, err = session.ExchangeKeysLocal(third, c, true)
	require.Error(t, err, "the third device gets no answer while the people decide")
	reqs := alice.Requests()
	require.Len(t, reqs, 1, "no second request")
	require.Equal(t, bobFP, reqs[0].Fingerprint)

	require.NoError(t, alice.AcceptRequest(bobFP))
	require.NoError(t, bob.AcceptRequest(""))
	requireUpLAN(t, alice, bob, aliceDone, bobDone)
}

// People take their time to compare words: a decision that comes after the
// key-exchange read deadline still pairs, on the joiner's dial and on the
// creator's dial (a role swap).
func TestLANPairing_ADecisionAfterTheKeyDeadlineStillPairs(t *testing.T) {
	if testing.Short() {
		t.Skip("two LAN pairs on loopback, about 3 s")
	}
	testkit.Swap(t, localKeyExchangeWait, 300*time.Millisecond)
	type dialCase struct {
		name       string
		blockAlice bool
	}
	cases := []dialCase{{"on the joiner's dial", false}, {"on the creator's dial", true}}
	testkit.RunTable(t, cases, func(c dialCase) string { return c.name }, func(t *testing.T, tc dialCase) error {
		shrinkRoleSwapEvery(t)
		alice, bob, stop := strangersLAN(t, tc.blockAlice)
		defer stop()
		aliceDone, bobDone := startPair(alice, bob)
		ra := waitRequest(t, alice, "alice prompts")
		rb := waitRequest(t, bob, "bob prompts")
		testkit.Eventually(t, 10*time.Second, 10*time.Millisecond, func() bool {
			return time.Since(ra.At) > 2*localKeyExchangeWait.Load() && time.Since(rb.At) > 2*localKeyExchangeWait.Load()
		}, "past the old read deadline on both sides")
		require.NoError(t, alice.AcceptRequest(ra.Fingerprint))
		require.NoError(t, bob.AcceptRequest(rb.Fingerprint))
		requireUpLAN(t, alice, bob, aliceDone, bobDone)
		return nil
	})
}

// A blocked contact is refused as before: the creator drops its dial without a
// prompt, and the joiner's connect fails.
func TestLANPairing_ABlockedContactIsRefusedWithoutAPrompt(t *testing.T) {
	if testing.Short() {
		t.Skip("a LAN pair on loopback, about 1 s")
	}
	alice, bob, stop := strangersLAN(t, false)
	defer stop()
	require.NoError(t, alice.AddressBook.AddContact(identity.Contact{Name: "b", Fingerprint: bob.session.OwnFingerprint, BlockedAt: time.Now()}))
	aliceDone, bobDone := startPair(alice, bob)
	require.Error(t, testkit.Within(15*time.Second, "bob JoinRoom", bobDone), "the joiner's connect fails")
	require.Empty(t, alice.Requests(), "no prompt for a blocked contact")
	alice.CancelPendingConnect()
	require.ErrorIs(t, testkit.Within(10*time.Second, "alice CreateRoom", aliceDone), ErrConnectCancelled)
}
