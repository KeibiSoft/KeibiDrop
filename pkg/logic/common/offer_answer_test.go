// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
// ABOUTME: An answer names the offer it answers: an old id takes nothing.
// ABOUTME: One pull per offer runs at a time; an accept after a failure resumes.

package common

import (
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"testing"

	"github.com/stretchr/testify/require"
)

// holdOfferPulls swaps startOfferPull for one that records each pull and runs
// none, so the test runs a held pull in step.
func holdOfferPulls(t *testing.T) *[]*TransferOffer {
	t.Helper()
	held := &[]*TransferOffer{}
	testkit.Swap(t, startOfferPull, func(_ *KeibiDrop, o *TransferOffer) { *held = append(*held, o) })
	return held
}

func newOfferKD(t *testing.T, id string) *KeibiDrop {
	t.Helper()
	kd := newBareKD()
	kd.running.Store(true)
	kd.Inbox = t.TempDir()
	kd.offer = &TransferOffer{
		ID: id, From: "friend-code", Count: 1, Names: []string{"a.bin"},
		Saved: map[string]string{}, Failed: map[string]string{},
	}
	return kd
}

func TestOffer_AnswerToAnotherOfferTakesNothing(t *testing.T) {
	held := holdOfferPulls(t)
	kd := newOfferKD(t, "o2")

	require.ErrorIs(t, kd.AcceptOfferID("o1"), ErrOfferGone, "accept of an older offer")
	require.ErrorIs(t, kd.AcceptOfferID(""), ErrOfferGone, "accept without an id")
	require.ErrorIs(t, kd.DeclineOfferID("o1"), ErrOfferGone, "decline of an older offer")
	require.Empty(t, *held, "a pull started")
	require.NotNil(t, kd.Offer(), "the offer waiting was dropped")
	require.False(t, kd.Offer().Accepted, "the offer waiting was accepted")

	require.NoError(t, kd.DeclineOfferID("o2"))
	require.Nil(t, kd.Offer())
	require.ErrorIs(t, kd.AcceptOfferID("o2"), ErrOfferGone, "accept of a declined offer")
}

func TestOffer_SecondAcceptWhilePullingStartsNoPull(t *testing.T) {
	held := holdOfferPulls(t)
	kd := newOfferKD(t, "o1")
	var events []string
	kd.OnEvent = func(e string) { events = append(events, e) }

	require.NoError(t, kd.AcceptOfferID("o1"))
	require.NoError(t, kd.AcceptOfferID("o1"), "second accept")
	require.NoError(t, kd.AcceptOffer(), "accept without an id")
	require.Len(t, *held, 1, "pulls started for one offer")

	// The held pull runs now and fails: no session. An accept then resumes it.
	kd.pullOffer((*held)[0])
	require.Equal(t, []string{"transfer_failed:a.bin:" + ErrInvalidSession.Error()}, events)
	require.NoError(t, kd.AcceptOfferID("o1"))
	require.Len(t, *held, 2, "pulls started after the failed one")
}
