// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/stretchr/testify/require"
)

// listenKD is an engine whose LAN listen (ListenLAN: nobody picked, TOFU)
// holds the connect slot; the listen's round ends once it is aborted, as its
// accept does.
func listenKD(t *testing.T) (*KeibiDrop, *inflightConnect) {
	t.Helper()
	peer := newLocalModePeer(t)
	kd := newBareKD()
	kd.logger = testkit.TestLogger(t)
	kd.session = peer.s
	kd.session.SetExpectedPeerFingerprint("TOFU")
	listen, joined, err := kd.beginConnect(originListen)
	require.NoError(t, err)
	require.False(t, joined)
	go func() {
		<-listen.abortCtx.Done()
		kd.endConnect(listen, ErrConnectCancelled)
	}()
	return kd, listen
}

// takesSlot runs beginConnect for o and reports whether it got the slot of
// its own (not joined to another connect).
func takesSlot(t *testing.T, kd *KeibiDrop, o connectOrigin) {
	t.Helper()
	var took bool
	require.NoError(t, testkit.Within(5*time.Second, "the connect ending the listen or returning", func() error {
		p, joined, err := kd.beginConnect(o)
		if err == nil && !joined {
			kd.endConnect(p, nil)
		}
		took = err == nil && !joined
		return nil
	}))
	require.True(t, took, "the connect takes the slot of the listen it ended; it must not fold into the listen")
}

// A person's connect while the LAN listen waits ends the listen and takes its
// slot, though both carry the TOFU marker: the join must dial.
func TestBeginConnect_APersonsConnectEndsTheLANListen(t *testing.T) {
	kd, listen := listenKD(t)
	takesSlot(t, kd, originUser)
	require.Error(t, listen.abortCtx.Err(), "the listen was ended")
	require.True(t, kd.lanListenDisplaced.Load(), "the listen knows another connect ended it")
}

// The watchdog, about to dial a contact, ends the passive listen too: a
// person's connect > the watchdog > the listen. The watchdog's dial sets the
// contact's code first, so that path must let it through as well.
func TestBeginConnect_TheWatchdogEndsTheLANListen(t *testing.T) {
	kd, listen := listenKD(t)
	contact := newLocalModePeer(t)
	require.NoError(t, kd.setPeerFingerprint(contact.s.OwnFingerprint, originWatchdog),
		"the watchdog may replace the listen's TOFU marker with its contact")
	takesSlot(t, kd, originWatchdog)
	require.Error(t, listen.abortCtx.Err(), "the listen was ended")
	require.Equal(t, contact.s.OwnFingerprint, kd.session.ExpectedPeerFingerprint)
}

// The listen never joins or ends another connect: it waits only on a free
// slot, and the surface starts it again once it is idle.
func TestBeginConnect_TheListenNeverJoinsOrEndsAnotherConnect(t *testing.T) {
	peer := newLocalModePeer(t)
	kd := newBareKD()
	kd.logger = testkit.TestLogger(t)
	kd.session = peer.s
	kd.session.SetExpectedPeerFingerprint("TOFU")
	person, joined, err := kd.beginConnect(originUser)
	require.NoError(t, err)
	require.False(t, joined)
	defer kd.endConnect(person, nil)

	_, _, err = kd.beginConnect(originListen)
	require.ErrorIs(t, err, ErrConnectInProgress)
	require.NoError(t, person.abortCtx.Err(), "the person's connect runs on")
}

// With no listen in flight a second call for the same peer still joins the
// one running.
func TestBeginConnect_ASamePeerCallStillJoinsWhenNoListenRuns(t *testing.T) {
	peer := newLocalModePeer(t)
	kd := newBareKD()
	kd.logger = testkit.TestLogger(t)
	kd.session = peer.s
	kd.session.SetExpectedPeerFingerprint("TOFU")

	first, joined, err := kd.beginConnect(originUser)
	require.NoError(t, err)
	require.False(t, joined)
	defer kd.endConnect(first, nil)

	second, joined, err := kd.beginConnect(originUser)
	require.NoError(t, err)
	require.True(t, joined, "no listen runs: the same-peer call joins")
	require.Same(t, first, second)
}

func listenInFlight(kd *KeibiDrop) bool {
	kd.mu.Lock()
	defer kd.mu.Unlock()
	return kd.inflight != nil && kd.inflight.origin == originListen
}

// Two desktops idle in Local mode both wait for taps. One joins the other's
// typed address: the join ends its own listen and dials, both people get the
// prompt, and they pair.
func TestListenLAN_ATypedAddressJoinEndsItsOwnListenAndPairs(t *testing.T) {
	if testing.Short() {
		t.Skip("a LAN pair on loopback, about 2 s")
	}
	alice, bob, stop := strangersLAN(t, false)
	defer stop()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	aliceListen := testkit.Go(func() error { return alice.ListenLAN(ctx) })
	bobListen := testkit.Go(func() error { return bob.ListenLAN(ctx) })
	testkit.Eventually(t, 5*time.Second, 5*time.Millisecond, func() bool { return listenInFlight(alice) && listenInFlight(bob) },
		"both wait for taps")

	// The desktop's Add with Alice's address typed in.
	require.NoError(t, bob.SetPeerDirectAddress("::1:"+strconv.Itoa(alice.InboundPort())))
	bobJoin := testkit.Go(bob.JoinRoom)
	require.ErrorIs(t, testkit.Within(5*time.Second, "bob's listen ends", bobListen), ErrConnectCancelled)

	ra := waitRequest(t, alice, "alice's listen answers the tap with a prompt")
	rb := waitRequest(t, bob, "bob prompts too")
	require.NoError(t, alice.AcceptRequest(ra.Fingerprint))
	require.NoError(t, bob.AcceptRequest(rb.Fingerprint))
	requireUpLAN(t, alice, bob, aliceListen, bobJoin)
}
