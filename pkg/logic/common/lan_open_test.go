// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"net"
	"sync"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	"github.com/stretchr/testify/require"
)

// openCreator is a creator on the open listener (ListenLAN: nobody picked)
// over a loopback listener.
func openCreator(t *testing.T) (*KeibiDrop, *localModePeer) {
	t.Helper()
	creator := newLocalModePeer(t)
	kd := newBareKD()
	kd.logger = testkit.TestLogger(t)
	kd.session = creator.s
	kd.listener = creator.ln
	kd.inboundPort = creator.port
	kd.IsLocalMode = true
	return kd, creator
}

// tapAndAccept is a device that taps the creator, accepts on its own side, and
// reports the creator's answer.
func tapAndAccept(j *localModePeer, addr string) <-chan error {
	out := make(chan error, 1)
	go func() {
		c, err := session.DialWithStableAddr("tcp", addr, 15*time.Second, testkit.DiscardLogger())
		if err != nil {
			out <- err
			return
		}
		defer c.Close()
		ks, err := session.ExchangeKeysLocal(j.s, c, true)
		if err != nil {
			out <- err
			return
		}
		if err := ks.SendDecision(true); err != nil {
			out <- err
			return
		}
		out <- ks.ReadDecision()
	}()
	return out
}

func requireCards(t *testing.T, kd *KeibiDrop, n int, what string) {
	t.Helper()
	testkit.Eventually(t, 10*time.Second, 5*time.Millisecond, func() bool { return len(kd.Requests()) == n }, what)
}

func answer(t *testing.T, c <-chan error, what string) error {
	t.Helper()
	return testkit.Within(10*time.Second, "no answer: "+what, func() error { return <-c })
}

// Two devices tap at once and both get a card. The person picks the second; it
// pairs, and the first hears that this side is busy.
func TestOpenLAN_TwoDevicesAtOnceThePersonPicksOneAndTheOtherHearsBusy(t *testing.T) {
	kd, creator := openCreator(t)
	a, b := newLocalModePeer(t), newLocalModePeer(t)
	done := make(chan error, 1)
	go func() { done <- kd.acceptLocalKeyExchange(kd.logger) }()

	aAnswer := tapAndAccept(a, creator.addr())
	requireCards(t, kd, 1, "a card for the first device")
	bAnswer := tapAndAccept(b, creator.addr())
	requireCards(t, kd, 2, "a card for the second device while the first card is up")

	require.NoError(t, kd.AcceptRequest(b.s.OwnFingerprint))
	require.NoError(t, answer(t, done, "the create"))
	require.NoError(t, answer(t, bAnswer, "the picked device"), "the picked device hears the accept")
	require.ErrorIs(t, answer(t, aAnswer, "the other device"), session.ErrPeerBusy, "the other device hears busy")
	require.Equal(t, b.s.OwnFingerprint, kd.session.ExpectedPeerFingerprint, "the session pins the picked device")
	require.Empty(t, kd.Requests(), "every card came down")
}

// A device marked mine connects with no prompt only while no other device
// waits. With a stranger's card up, it gets a card too, and the person picks.
func TestOpenLAN_ATrustedDeviceWhileAnotherWaitsGetsACardToo(t *testing.T) {
	kd, creator := openCreator(t)
	stranger, mine := newLocalModePeer(t), newLocalModePeer(t)
	ab, err := identity.LoadAddressBook(t.TempDir(), nil)
	require.NoError(t, err)
	require.NoError(t, ab.AddContact(identity.Contact{Name: "Laptop", Fingerprint: mine.s.OwnFingerprint, Trust: identity.TrustMine}))
	kd.AddressBook = ab
	done := make(chan error, 1)
	go func() { done <- kd.acceptLocalKeyExchange(kd.logger) }()

	strangerAnswer := tapAndAccept(stranger, creator.addr())
	requireCards(t, kd, 1, "the stranger's card")
	mineAnswer := tapAndAccept(mine, creator.addr())
	requireCards(t, kd, 2, "the trusted device gets a card: another device waits")

	require.NoError(t, kd.AcceptRequest(mine.s.OwnFingerprint))
	require.NoError(t, answer(t, done, "the create"))
	require.NoError(t, answer(t, mineAnswer, "the trusted device"))
	require.ErrorIs(t, answer(t, strangerAnswer, "the stranger"), session.ErrPeerBusy)
}

// A decline of one of two waiting devices keeps the create going for the other.
func TestOpenLAN_DecliningOneOfTwoKeepsTheOtherWaiting(t *testing.T) {
	kd, creator := openCreator(t)
	a, b := newLocalModePeer(t), newLocalModePeer(t)
	done := make(chan error, 1)
	go func() { done <- kd.acceptLocalKeyExchange(kd.logger) }()

	aAnswer := tapAndAccept(a, creator.addr())
	requireCards(t, kd, 1, "the first card")
	bAnswer := tapAndAccept(b, creator.addr())
	requireCards(t, kd, 2, "the second card")

	require.NoError(t, kd.DeclineRequest(a.s.OwnFingerprint))
	require.ErrorIs(t, answer(t, aAnswer, "the declined device"), session.ErrPeerDeclined)
	requireCards(t, kd, 1, "the other card stays")
	select {
	case err := <-done:
		t.Fatalf("the create ended with a device still waiting: %v", err)
	default:
	}
	require.NoError(t, kd.AcceptRequest(b.s.OwnFingerprint))
	require.NoError(t, answer(t, done, "the create"))
	require.NoError(t, answer(t, bAnswer, "the picked device"))
}

// A device that asks again and again shows one card and notifies once a
// minute, so retries never bomb the person. Another device notifies on its
// own.
func TestRaiseRequest_TheSameDeviceAskingAgainNotifiesOnce(t *testing.T) {
	kd := newBareKD()
	kd.logger = testkit.TestLogger(t)
	var mu sync.Mutex
	var events []string
	kd.OnEvent = func(e string) { mu.Lock(); events = append(events, e); mu.Unlock() }
	one, other := newLocalModePeer(t).s.OwnFingerprint, newLocalModePeer(t).s.OwnFingerprint

	for i := 0; i < 3; i++ {
		kd.raiseRequest(newPendingRequest(one, "", "", IntentConnect, requestFromLAN))
	}
	kd.raiseRequest(newPendingRequest(other, "", "", IntentConnect, requestFromLAN))

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, events, 2, "one notification per device: %q", events)
	require.Len(t, kd.Requests(), 2, "one card per device")
}

// A joiner turned away before the keys (too many devices waiting) stops with
// ErrPeerBusy, not a key error.
func TestLocalKeys_AJoinerTurnedAwayBeforeTheKeysHearsBusy(t *testing.T) {
	joiner := newLocalModePeer(t)
	creatorEnd, joinerEnd := net.Pipe()
	defer creatorEnd.Close()
	defer joinerEnd.Close()
	go func() {
		var m map[string]any
		_ = session.DecodeKeyExchange(creatorEnd, &m)
		_ = session.SendLocalBusy(creatorEnd)
	}()
	_, err := session.ExchangeKeysLocal(joiner.s, joinerEnd, true)
	require.ErrorIs(t, err, session.ErrPeerBusy)
}

// A held exchange leaves the creator's session alone until its device is
// picked, so a second device's exchange never puts its keys under the first.
func TestLocalKeys_AHeldExchangeLeavesTheSessionAloneUntilPicked(t *testing.T) {
	creator, joiner := newLocalModePeer(t), newLocalModePeer(t)
	creatorEnd, joinerEnd := net.Pipe()
	defer creatorEnd.Close()
	defer joinerEnd.Close()
	go func() { _, _ = session.ExchangeKeysLocal(joiner.s, joinerEnd, true) }()

	ks, err := session.ExchangeKeysLocalHeld(creator.s, creatorEnd)
	require.NoError(t, err)
	require.Equal(t, "TOFU", creator.s.ExpectedPeerFingerprint, "nothing pinned before the pick")
	require.NoError(t, ks.StorePeerKeys(creator.s))
	require.Equal(t, joiner.s.OwnFingerprint, creator.s.ExpectedPeerFingerprint, "picked: the device's code is pinned")
}

// An attacker can make a new identity for every attempt. Past the cap on new
// strangers per minute a stranger hears busy and gets no card; a contact still
// gets one.
func TestOpenLAN_ManyNewStrangersAMinuteDoNotBombThePerson(t *testing.T) {
	testkit.Swap(t, strangerCardsPerMinute, 2)
	kd, creator := openCreator(t)
	friend := newLocalModePeer(t)
	ab, err := identity.LoadAddressBook(t.TempDir(), nil)
	require.NoError(t, err)
	require.NoError(t, ab.AddContact(identity.Contact{Name: "Friend", Fingerprint: friend.s.OwnFingerprint, Trust: identity.TrustFriend}))
	kd.AddressBook = ab
	done := make(chan error, 1)
	go func() { done <- kd.acceptLocalKeyExchange(kd.logger) }()

	for i := 1; i <= 2; i++ {
		_ = tapAndAccept(newLocalModePeer(t), creator.addr())
		requireCards(t, kd, i, "a card for each new stranger within the cap")
	}
	require.ErrorIs(t, answer(t, tapAndAccept(newLocalModePeer(t), creator.addr()), "the third stranger"), session.ErrPeerBusy,
		"a third new stranger in the same minute hears busy")
	requireCards(t, kd, 2, "and gets no card")

	friendAnswer := tapAndAccept(friend, creator.addr())
	requireCards(t, kd, 3, "a contact still gets its card")
	require.NoError(t, kd.AcceptRequest(friend.s.OwnFingerprint))
	require.NoError(t, answer(t, done, "the create"))
	require.NoError(t, answer(t, friendAnswer, "the friend"))
}

// shortDrain ends closeAfterAnswer's drain after 100 ms. A write to
// answerDrainWait instead races a drain that an earlier test left running.
type shortDrain struct{ *net.TCPConn }

func (c shortDrain) SetReadDeadline(time.Time) error {
	return c.TCPConn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
}

// Our last word must reach a device that sent bytes we never read: on Windows
// the reset of a plain close drops it. The joiner reads only after the
// creator's close finished.
func TestCloseAfterAnswer_TheAnswerSurvivesBytesWeNeverRead(t *testing.T) {
	creator, joiner := lanKeyConnPair(t)
	_, err := joiner.Write([]byte(`{"decision":"accept"}` + "\n"))
	require.NoError(t, err)

	require.NoError(t, session.SendLocalBusy(creator))
	<-closeAfterAnswer(shortDrain{creator.(*net.TCPConn)})

	var m map[string]any
	require.NoError(t, session.DecodeKeyExchange(joiner, &m), "the joiner still reads the answer")
	require.Equal(t, true, m["busy"])
}
