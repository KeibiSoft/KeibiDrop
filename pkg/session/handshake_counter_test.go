// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package session

import (
	"errors"
	"io"
	"net"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	kbc "github.com/KeibiSoft/KeibiDrop/pkg/crypto"
)

// counterStore stands for one side's contact store on disk: it keeps its values
// across a restart (resetReplayMemoriesForTest), as the file does. Its rule is the
// one of identity.AddressBook.CheckHandshakeCounter.
type counterStore struct {
	mu      sync.Mutex
	out, in uint64
}

func (c *counterStore) next() (uint64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.out++
	return c.out, nil
}

func (c *counterStore) check(ctr uint64, commit bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case ctr == 0 && c.in == 0:
	case ctr <= c.in:
		return errors.New("stale handshake counter")
	case commit:
		c.in = ctr
	}
	return nil
}

func (c *counterStore) mark() uint64 { c.mu.Lock(); defer c.mu.Unlock(); return c.in }

// countingPair is v2Pair with both sides keeping counters for each other.
func countingPair(t *testing.T) (alice, bob *Session, aliceStore, bobStore *counterStore) {
	t.Helper()
	alice, bob = v2Pair(t)
	aliceStore, bobStore = &counterStore{}, &counterStore{}
	alice.HSCounterOut, alice.HSCounterIn = aliceStore.next, aliceStore.check
	bob.HSCounterOut, bob.HSCounterIn = bobStore.next, bobStore.check
	return alice, bob, aliceStore, bobStore
}

// recordWithRequest records bob's handshake, its confirmation and one request
// frame, as an attacker on the path would.
func recordWithRequest(t *testing.T, bob *Session, request string) []byte {
	t.Helper()
	rec := &writeSink{}
	require.NoError(t, PerformOutboundHandshakeOnConn(bob, rec))
	_, out := bob.BothConns()
	_, err := out.Write([]byte(request))
	require.NoError(t, err)
	return append([]byte(nil), rec.buf.Bytes()...)
}

// deliverAll plays a recording to alice and, when she takes it, reads the first
// request. The writer runs alongside, so a refusal early in the flight never
// leaves it blocked.
func deliverAll(t *testing.T, alice *Session, wire []byte) (string, error) {
	t.Helper()
	near, far := net.Pipe()
	defer func() { _ = near.Close(); _ = far.Close() }()
	go func() { _, _ = far.Write(wire) }()
	if err := PerformInboundHandshake(alice, near); err != nil {
		return "", err
	}
	buf := make([]byte, 128)
	n, err := io.ReadAtLeast(alice.InboundConn(), buf, 1)
	return string(buf[:n]), err
}

// The attack of experiments/2026-12-06-crypto-replay-after-restart, closed: a
// recorded handshake and request, played to an acceptor that restarted, is
// refused, because the counter it carries is not above the mark on disk.
func TestHandshakeCounter_AReplayAfterARestartIsRefused(t *testing.T) {
	alice, bob, _, _ := countingPair(t)
	wire := recordWithRequest(t, bob, "DELETE /photos/2026")
	got, err := deliverAll(t, alice, wire)
	require.NoError(t, err)
	require.Equal(t, "DELETE /photos/2026", got)

	resetReplayMemoriesForTest() // the acceptor restarts: the keys it saw are gone, its contact store is not
	_, err = deliverAll(t, alice, wire)
	require.ErrorIs(t, err, ErrHandshakeReplay)
}

// Every handshake to a saved friend carries the next value, and the acceptor's
// mark follows each confirmed one.
func TestHandshakeCounter_EachHandshakeCountsUp(t *testing.T) {
	alice, bob, aliceStore, _ := countingPair(t)
	for want := uint64(1); want <= 3; want++ {
		wire := recordWithRequest(t, bob, "hello")
		require.Equal(t, want, wireMessage(t, wire).Ctr)
		_, err := deliverAll(t, alice, wire)
		require.NoError(t, err)
		require.Equal(t, want, aliceStore.mark())
	}
}

// A friend that counts cannot be talked down: a version-1 handshake carries no
// counter, and neither does a version-2 one without it; both are refused.
func TestHandshakeCounter_ACountingFriendCannotBeTalkedDown(t *testing.T) {
	alice, bob, aliceStore, _ := countingPair(t)
	_, err := deliverAll(t, alice, recordWithRequest(t, bob, "hello"))
	require.NoError(t, err)
	require.Equal(t, uint64(1), aliceStore.mark())

	resetReplayMemoriesForTest()
	bob.HSCounterOut = nil // a version-2 flight without a counter
	_, err = deliverAll(t, alice, recordWithRequest(t, bob, "hello"))
	require.ErrorIs(t, err, ErrHandshakeReplay)

	resetReplayMemoriesForTest()
	bob.SetPeerInfo(ProtocolVersion, []string{CapNames, CapSalt1}, "", "") // bob now believes alice is older: version 1
	wire := recordWithRequest(t, bob, "hello")
	require.Zero(t, wireMessage(t, wire).HS)
	_, err = deliverAll(t, alice, wire)
	require.ErrorIs(t, err, ErrHandshakeReplay)
}

// A forged handshake with a huge counter is refused at the key confirmation and
// never raises the mark, so it cannot lock the real friend out.
func TestHandshakeCounter_AForgedHandshakeCannotRaiseTheMark(t *testing.T) {
	alice, bob, aliceStore, _ := countingPair(t)
	forged := editHandshake(t, recordHandshake(t, bob), func(m *PeerHandshakeMessage) {
		m.EncSeeds["x25519"] = encodeBase64(testkit.RandBytes(t, kbc.WrappedSeedSize))
		m.Ctr = 1 << 40
	})
	_, _, err := deliverHandshake(t, alice, forged)
	require.ErrorIs(t, err, ErrKeyNotConfirmed)
	require.Zero(t, aliceStore.mark(), "an unconfirmed handshake raised the counter mark")

	_, err = deliverAll(t, alice, recordWithRequest(t, bob, "still welcome"))
	require.NoError(t, err, "the real friend is still welcome after the forgery")
}

// A friend on an older build, version 1 with no counters, that never counted
// still connects, also after a restart: the mark stays 0. This keeps friends on
// 0.5.x working (the interop floor); only a friend that once counted is held to it.
func TestHandshakeCounter_AFriendThatNeverCountedConnectsOnVersion1(t *testing.T) {
	alice, bob, aliceStore, _ := countingPair(t)
	bob.HSCounterOut, bob.HSCounterIn = nil, nil                           // an older build keeps no counters
	bob.SetPeerInfo(ProtocolVersion, []string{CapNames, CapSalt1}, "", "") // and speaks version 1
	for range 2 {
		resetReplayMemoriesForTest() // a restart between the two
		wire := recordWithRequest(t, bob, "hello")
		require.Zero(t, wireMessage(t, wire).HS)
		got, err := deliverAll(t, alice, wire)
		require.NoError(t, err)
		require.Equal(t, "hello", got)
	}
	require.Zero(t, aliceStore.mark(), "a friend that sends no counter leaves the mark at 0")
}
