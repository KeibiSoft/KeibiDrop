// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
//
// ABOUTME: A send to a friend who does not take it ends with "<name> did not
// ABOUTME: answer." after SendAnswerWait, from either side of the connect.

package tests

import (
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/logic/common"
	"github.com/stretchr/testify/require"
)

// TestSend_FriendWhoDoesNotAnswer: friends are online and nobody accepts. A
// send ends with "<name> did not answer." soon after SendAnswerWait, as creator
// and as joiner, and the receiver's request lapses with it.
func TestSend_FriendWhoDoesNotAnswer(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping in short mode")
	}
	oldWait := common.SendAnswerWait
	common.SendAnswerWait = 2 * time.Second
	t.Cleanup(func() { common.SendAnswerWait = oldWait })
	oldTick := common.PresenceHeartbeatInterval
	common.PresenceHeartbeatInterval = 2 * time.Second
	t.Cleanup(func() { common.PresenceHeartbeatInterval = oldTick })

	w := newPairingWorld(t, 180*time.Second)
	alice := w.device("Alice")
	bob := w.device("Bob")
	require.NoError(t, alice.kd.AddressBook.Add("Bob", bob.fp()))
	require.NoError(t, alice.kd.AddressBook.Save())
	require.NoError(t, bob.kd.AddressBook.Add("Alice", alice.fp()))
	require.NoError(t, bob.kd.AddressBook.Save())
	go alice.kd.StartPresenceHeartbeat(w.ctx)
	go bob.kd.StartPresenceHeartbeat(w.ctx)

	names := map[*pairingPeer]string{alice: "Alice", bob: "Bob"}
	creator, joiner := alice, bob
	if bob.fp() < alice.fp() {
		creator, joiner = bob, alice
	}
	type sendCase struct {
		name     string
		from, to *pairingPeer
	}
	testkit.RunTable(t, []sendCase{
		{"the sender creates the room", creator, joiner},
		{"the sender joins the room", joiner, creator},
	}, func(c sendCase) string { return c.name }, func(t *testing.T, c sendCase) error {
		paths := writeSendFiles(t, t.TempDir(), map[string]int{"note.txt": 1024})
		var sendErr error
		start := time.Now()
		// A creator gives up at the end of the round that passes the wait:
		// one round is 15 s. The old code waited 595 s here.
		if err := testkit.Within(45*time.Second, "the send to a friend who does not answer", func() error {
			sendErr = c.from.kd.Send(names[c.to], []string{paths["note.txt"]}, "")
			return nil
		}); err != nil {
			return err
		}
		require.ErrorIs(t, sendErr, common.ErrNoAnswer)
		require.Equal(t, names[c.to]+" did not answer.", sendErr.Error())
		require.Less(t, time.Since(start), common.SendAnswerWait+35*time.Second)

		// The knock reached the friend as a request, which lapsed.
		c.to.waitEvent(t, "transfer_offer:"+c.from.fp(), 10*time.Second)
		testkit.Eventually(t, common.SendAnswerWait+10*time.Second, 50*time.Millisecond,
			func() bool { return len(c.to.kd.Requests()) == 0 },
			"the friend's request lapses when the sender stops waiting")
		require.False(t, c.from.kd.IsRunning(), "nothing connected")
		require.False(t, c.to.kd.IsRunning(), "nothing connected")
		return nil
	})
}
