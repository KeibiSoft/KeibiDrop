// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"io"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	"github.com/stretchr/testify/require"
)

// A friend accepts, then leaves before this side answers. This side's prompt
// comes down by itself, and the friend's next attempt pairs.
func TestLANPairing_AFriendWhoAcceptedAndLeftTakesThePromptDownAndItsRetryPairs(t *testing.T) {
	if testing.Short() {
		t.Skip("a LAN pair on loopback, about 2 s")
	}
	alice, bob, stop := strangersLAN(t, false)
	defer stop()
	aliceFP, bobFP := alice.session.OwnFingerprint, bob.session.OwnFingerprint
	aliceDone := testkit.Go(alice.CreateRoom)

	// Bob's first attempt, in order: the real key exchange, Bob's accept, then
	// Bob's app goes away, all before Alice answers.
	addr := net.JoinHostPort(bob.PeerIPv6IP, strconv.Itoa(bob.session.PeerPort))
	var c net.Conn
	testkit.Eventually(t, 10*time.Second, 10*time.Millisecond, func() bool {
		var err error
		c, err = net.Dial("tcp", addr)
		return err == nil
	}, "alice listens")
	ks, err := session.ExchangeKeysLocal(bob.session, c, true)
	require.NoError(t, err)
	r := waitRequest(t, alice, "alice prompts for bob's first attempt")
	require.Equal(t, bobFP, r.Fingerprint)
	require.NoError(t, ks.SendDecision(true))
	require.NoError(t, c.Close())

	testkit.Eventually(t, 10*time.Second, 5*time.Millisecond, func() bool { return len(alice.Requests()) == 0 },
		"alice's prompt comes down by itself once bob left after his accept")

	// Bob tries again, for real: Alice's listener serves it and the pair comes
	// up.
	bobDone := testkit.Go(bob.JoinRoom)
	require.Equal(t, bobFP, waitRequest(t, alice, "alice's listener serves bob's retry").Fingerprint)
	waitRequest(t, bob, "bob prompts for alice")
	require.NoError(t, alice.AcceptRequest(bobFP))
	require.NoError(t, bob.AcceptRequest(aliceFP))
	requireUpLAN(t, alice, bob, aliceDone, bobDone)
}

// lanKeyConnPair is a connected TCP pair on loopback: the creator's accepted
// side and the joiner's dialed side.
func lanKeyConnPair(t *testing.T) (creator, joiner net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	joiner, err = net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	creator, err = ln.Accept()
	require.NoError(t, err)
	t.Cleanup(func() { _ = creator.Close(); _ = joiner.Close() })
	return creator, joiner
}

const testKeyMessage = `{"public_keys":{},"confirm":true}` + "\n"

// An attempt left behind in the listener's queue by a device that already
// closed it raises no prompt: no request, no notification for a pairing nobody
// can finish.
func TestLANKeyExchange_AnAttemptWhoseDeviceLeftRaisesNoPrompt(t *testing.T) {
	testkit.Swap(t, peerLeftProbe, 300*time.Millisecond) // room for the close to land on a loaded machine
	creator, joiner := lanKeyConnPair(t)
	_, err := joiner.Write([]byte(testKeyMessage))
	require.NoError(t, err)
	require.NoError(t, joiner.Close())

	_, _, _, err = peekLocalPeer(creator)
	require.ErrorIs(t, err, session.ErrPeerEndedPairing)
}

// A joiner that is still there goes on as before: the look past its key
// message loses no byte.
func TestLANKeyExchange_ALiveAttemptKeepsEveryByte(t *testing.T) {
	creator, joiner := lanKeyConnPair(t)
	_, err := joiner.Write([]byte(testKeyMessage + "X"))
	require.NoError(t, err)

	replay, _, confirm, err := peekLocalPeer(creator)
	require.NoError(t, err)
	require.True(t, confirm)
	got := make([]byte, len(testKeyMessage)+1)
	_, err = io.ReadFull(replay, got)
	require.NoError(t, err)
	require.Equal(t, testKeyMessage+"X", string(got))
}
