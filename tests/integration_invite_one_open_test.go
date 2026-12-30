// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
//
// ABOUTME: A device has one open invite: a new one closes the one before, here
// ABOUTME: and on the relay, and the answer to the newest always arrives.

package tests

import (
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
	"github.com/KeibiSoft/KeibiDrop/pkg/logic/common"
	"github.com/stretchr/testify/require"
)

// The app waits for answers from the first invite on. An invite made later was
// not polled until an older one ended, so a friend's answer stayed on the relay
// and nothing showed here (2026-12-29: three answers in a row, none seen).
func TestInvite_TheAnswerToTheNewestArrivesWhileAWaitRuns(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping in short mode")
	}
	w := newPairingWorld(t, 60*time.Second)
	w.relay.Hold = 30 * time.Second // as the real relay: no poll ends by itself in this test
	alice := w.device("Alice")
	bob := w.device("Bob")

	answers, failures := make(chan *common.InviteAnswer, 4), make(chan error, 16)
	waiter := common.NewInviteWaiter(w.ctx, alice.kd, func(a *common.InviteAnswer) { answers <- a }, func(err error) { failures <- err })
	var newest *common.Invite
	for range 3 { // a person presses Show code three times
		polls := w.relay.InvitePolls()
		inv, err := alice.kd.InviteCreate(common.InviteFormCode, identity.TrustFriend)
		require.NoError(t, err)
		waiter.Start()
		newest = inv
		testkit.Eventually(t, 10*time.Second, 5*time.Millisecond, func() bool { return w.relay.InvitePolls() > polls }, "the wait for this invite")
	}

	offer, err := bob.kd.InviteJoin(newest.Code)
	require.NoError(t, err)
	go func() { _ = bob.kd.AcceptRequest(offer.Fingerprint) }()

	require.NoError(t, testkit.Within(10*time.Second, "the answer to the newest invite", func() error {
		require.Equal(t, bob.fp(), (<-answers).Fingerprint)
		return nil
	}))
	require.Empty(t, failures, "closing the older ones is no failure to report")
}

func TestInvite_ANewOneClosesTheOneBefore(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping in short mode")
	}
	w := newPairingWorld(t, 60*time.Second)
	alice := w.device("Alice")
	bob := w.device("Bob")

	link, err := alice.kd.InviteCreate(common.InviteFormLink, identity.TrustFriend)
	require.NoError(t, err)
	require.Empty(t, link.Replaced)
	code, err := alice.kd.InviteCreate(common.InviteFormCode, identity.TrustFriend)
	require.NoError(t, err)

	require.Equal(t, []string{link.ID}, code.Replaced, "the caller hears which invite it closed")
	require.Equal(t, []string{code.ID}, alice.kd.OpenInvites())

	// The friend who still has the link hears so at once, and does not wait in
	// a room nobody comes to.
	_, err = bob.kd.InviteJoin(link.Link)
	require.ErrorIs(t, err, common.ErrInviteUsed)
	_, err = bob.kd.InviteJoin(code.Code)
	require.NoError(t, err)
}

func TestInvite_CancelClosesItForTheFriendToo(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping in short mode")
	}
	w := newPairingWorld(t, 60*time.Second)
	alice := w.device("Alice")
	bob := w.device("Bob")

	inv, err := alice.kd.InviteCreate(common.InviteFormLink, identity.TrustFriend)
	require.NoError(t, err)
	alice.kd.InviteCancel(inv.ID)
	require.Empty(t, alice.kd.OpenInvites())
	WaitForCondition(t, 10*time.Second, 50*time.Millisecond, func() bool {
		_, err := bob.kd.InviteJoin(inv.Link)
		return err != nil
	}, "waiting for the cancelled link to stop working")
}

// Bob's answer is on the relay when Alice makes a new invite: he is not lost,
// and Carol's answer to the new one arrives as well.
func TestInvite_AnAnswerAlreadyGivenSurvivesANewInvite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping in short mode")
	}
	w := newPairingWorld(t, 60*time.Second)
	alice := w.device("Alice")
	bob := w.device("Bob")

	first, err := alice.kd.InviteCreate(common.InviteFormLink, identity.TrustFriend)
	require.NoError(t, err)
	offer, err := bob.kd.InviteJoin(first.Link)
	require.NoError(t, err)
	go func() { _ = bob.kd.AcceptRequest(offer.Fingerprint) }()
	WaitForCondition(t, 10*time.Second, 20*time.Millisecond, func() bool {
		return w.relay.InviteAnswers() == 1
	}, "waiting for Bob's answer to reach the relay")

	second, err := alice.kd.InviteCreate(common.InviteFormCode, identity.TrustFriend)
	require.NoError(t, err)
	require.Empty(t, second.Replaced, "an invite with an answer is not closed")
	carol := w.device("Carol")
	offer, err = carol.kd.InviteJoin(second.Code)
	require.NoError(t, err)
	go func() { _ = carol.kd.AcceptRequest(offer.Fingerprint) }()

	var came []string
	for range 2 {
		ans, err := alice.kd.InviteAwait(w.ctx)
		require.NoError(t, err)
		came = append(came, ans.Fingerprint)
	}
	require.ElementsMatch(t, []string{bob.fp(), carol.fp()}, came)
	require.Empty(t, alice.kd.OpenInvites())
}

// The relay does not take the closing of the older invite: that one stays open
// and works, and the answer to the newest arrives all the same.
func TestInvite_AnOlderOneThatCannotBeClosedDoesNotHideTheNewest(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping in short mode")
	}
	w := newPairingWorld(t, 60*time.Second)
	w.relay.Hold = 30 * time.Second
	alice := w.device("Alice")
	bob := w.device("Bob")

	answers := make(chan *common.InviteAnswer, 4)
	waiter := common.NewInviteWaiter(w.ctx, alice.kd, func(a *common.InviteAnswer) { answers <- a }, func(error) {})
	link, err := alice.kd.InviteCreate(common.InviteFormLink, identity.TrustFriend)
	require.NoError(t, err)
	waiter.Start()
	testkit.Eventually(t, 10*time.Second, 5*time.Millisecond, func() bool { return w.relay.InvitePolls() > 0 }, "the wait for the link")

	w.relay.RefuseAnswers.Store(1000)
	code, err := alice.kd.InviteCreate(common.InviteFormCode, identity.TrustFriend)
	w.relay.RefuseAnswers.Store(1) // and one refusal does not lose the friend's answer
	require.NoError(t, err)
	require.Empty(t, code.Replaced)
	require.ElementsMatch(t, []string{link.ID, code.ID}, alice.kd.OpenInvites())

	offer, err := bob.kd.InviteJoin(code.Code)
	require.NoError(t, err)
	go func() { _ = bob.kd.AcceptRequest(offer.Fingerprint) }()
	require.NoError(t, testkit.Within(10*time.Second, "the answer to the newest invite", func() error {
		require.Equal(t, bob.fp(), (<-answers).Fingerprint)
		return nil
	}))
}
