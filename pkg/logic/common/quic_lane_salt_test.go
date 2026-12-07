// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

// ABOUTME: The QUIC lane on the real dial and accept paths: every conn salts its key, a friend
// ABOUTME: that does not salt gets no lane, and a recorded lane conn played again is refused.

package common

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"

	kbc "github.com/KeibiSoft/KeibiDrop/pkg/crypto"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	"github.com/KeibiSoft/KeibiDrop/pkg/transport"
	"github.com/stretchr/testify/require"
)

var laneMagic = []byte{'K', 'D', 'Q', '1'}

// readLaneStart reads what a lane conn sends first: the salt header, then one frame.
func readLaneStart(t *testing.T, c net.Conn) (salt, nonce, ct []byte) {
	t.Helper()
	require.NoError(t, c.SetReadDeadline(time.Now().Add(15*time.Second)))
	head := make([]byte, 4)
	_, err := io.ReadFull(c, head)
	require.NoError(t, err)
	require.Equal(t, laneMagic, head, "a lane conn leads with its salt header")
	salt = make([]byte, kbc.ConnSaltSize)
	_, err = io.ReadFull(c, salt)
	require.NoError(t, err)
	_, err = io.ReadFull(c, head)
	require.NoError(t, err)
	body := make([]byte, binary.BigEndian.Uint32(head))
	_, err = io.ReadFull(c, body)
	require.NoError(t, err)
	return salt, body[:kbc.NonceSize], body[kbc.NonceSize:]
}

func sharesKeystream(ptA, ptB, ctA, ctB []byte) bool {
	n := min(len(ptA), len(ptB))
	for i := range n {
		if ctA[i]^ctB[i] != ptA[i]^ptB[i] {
			return false
		}
	}
	return n > 0
}

// laneMsgs are two different first messages of the same length.
var laneMsgs = [][]byte{bytes.Repeat([]byte("A"), 64), bytes.Repeat([]byte("B"), 64)}

// The retry loop and the redial after a lane drop both dial again under one TCP handshake.
// Each dial must seal under a key of its own.
func TestQUICLaneRedialFreshKeystream(t *testing.T) {
	alice, _ := handshakenSessionPair(t) // alice dials

	ln, err := transport.QUIC().Listen("127.0.0.1:0") // raw: no SecureConn on this end
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	var salts, nonces, cts [][]byte
	for i, msg := range laneMsgs {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		conn, mc, dErr := DialQUICControl(ctx, alice, ln.Addr().String())
		cancel()
		require.NoError(t, dErr, "dial %d", i)
		_, err = conn.Write(msg)
		require.NoError(t, err)
		raw, aErr := ln.Accept()
		require.NoError(t, aErr)
		salt, nonce, ct := readLaneStart(t, raw)
		salts, nonces, cts = append(salts, salt), append(nonces, nonce), append(cts, ct)
		_ = raw.Close()
		_ = conn.Close()
		_ = mc.Close()
	}
	require.Equal(t, nonces[0], nonces[1], "both dials start at counter 1")
	require.NotEqual(t, salts[0], salts[1])
	require.False(t, sharesKeystream(laneMsgs[0], laneMsgs[1], cts[0], cts[1]),
		"two dials under one handshake reused a keystream")
}

// The listener keys every accepted conn from the same lane key, so its writes on two accepts
// under one handshake must not share a keystream either.
func TestQUICLaneReacceptFreshKeystream(t *testing.T) {
	_, bob := handshakenSessionPair(t) // bob accepts

	ln, err := ListenQUICControl(bob, "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	var salts, nonces, cts [][]byte
	for i, msg := range laneMsgs {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		raw, dErr := transport.DialQUICMigratable(ctx, ln.Addr().String()) // raw: no SecureConn
		cancel()
		require.NoError(t, dErr, "dial %d", i)
		_, err = raw.Write([]byte{0}) // a stream is announced by its first byte
		require.NoError(t, err)
		sc, aErr := ln.Accept()
		require.NoError(t, aErr)
		_, err = sc.Write(msg)
		require.NoError(t, err)
		salt, nonce, ct := readLaneStart(t, raw)
		salts, nonces, cts = append(salts, salt), append(nonces, nonce), append(cts, ct)
		_ = sc.Close()
		_ = raw.Close()
	}
	require.Equal(t, nonces[0], nonces[1], "both accepts start at counter 1")
	require.NotEqual(t, salts[0], salts[1])
	require.False(t, sharesKeystream(laneMsgs[0], laneMsgs[1], cts[0], cts[1]),
		"two accepts under one handshake reused a keystream")
}

// A friend on a build that does not salt lane conns gets no lane at all, on either half.
func TestQUICLaneNeedsTheFriendsSaltCap(t *testing.T) {
	alice, bob := handshakenSessionPair(t)
	require.True(t, alice.PeerHas(session.CapSalt1), "two current builds salt")

	version, caps, name, kind := alice.PeerInfo()
	older := make([]string, 0, len(caps))
	for _, c := range caps {
		if c != session.CapSalt1 {
			older = append(older, c)
		}
	}
	alice.SetPeerInfo(version, older, name, kind)
	bob.SetPeerInfo(version, older, name, kind)

	_, _, err := DialQUICControl(context.Background(), alice, "127.0.0.1:1")
	require.ErrorIs(t, err, errLaneUnsalted, "no dial toward a friend that does not salt")
	_, err = ListenQUICControl(bob, "127.0.0.1:0")
	require.ErrorIs(t, err, errLaneUnsalted, "no listener for a friend that does not salt")
}

// recordConn is a net.Conn that keeps what is written to it.
type recordConn struct {
	net.Conn
	buf bytes.Buffer
}

func (c *recordConn) Write(p []byte) (int, error) { return c.buf.Write(p) }

// A lane conn recorded on the way and played into the real listener again is refused.
func TestQUICLaneListenerRefusesAReplayedConn(t *testing.T) {
	alice, bob := handshakenSessionPair(t)
	ln, err := ListenQUICControl(bob, "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	// What alice's dial sends, recorded.
	rec := &recordConn{}
	w, err := session.NewLaneConn(rec, alice.SEKOutboundQUIC, alice.NegotiatedSuite(), session.NoncePrefixOutbound)
	require.NoError(t, err)
	w.SetKeyUpdate(alice.UseKeyUpdate())
	msg := []byte("a control message")
	_, err = w.Write(msg)
	require.NoError(t, err)
	wire := rec.buf.Bytes()

	playInto := func() (net.Conn, func()) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		raw, dErr := transport.DialQUICMigratable(ctx, ln.Addr().String())
		require.NoError(t, dErr)
		_, err := raw.Write(wire)
		require.NoError(t, err)
		sc, aErr := ln.Accept()
		require.NoError(t, aErr)
		require.NoError(t, sc.SetReadDeadline(time.Now().Add(15*time.Second)))
		return sc, func() { _ = sc.Close(); _ = raw.Close() }
	}

	first, done1 := playInto()
	defer done1()
	got := make([]byte, len(msg))
	_, err = io.ReadFull(first, got)
	require.NoError(t, err, "the first time, the conn opens")
	require.Equal(t, msg, got)

	again, done2 := playInto()
	defer done2()
	_, err = again.Read(make([]byte, len(msg)))
	require.ErrorIs(t, err, session.ErrSaltReplay, "the same conn played again is refused")
}
