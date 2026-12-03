// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: A direct reconnect where the responder joins after the initiator's
// ABOUTME: first attempt failed pairs the legs of one attempt, not a stale leg.

package session

import (
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/config"
	kbc "github.com/KeibiSoft/KeibiDrop/pkg/crypto"
)

// reconnectPeer is one side of a direct reconnect on loopback.
type reconnectPeer struct {
	s  *Session
	ln *net.TCPListener
	rm *ReconnectManager
}

func newReconnectPeer(t *testing.T, outPort, inPort int) *reconnectPeer {
	t.Helper()
	s, err := InitSession(testkit.DiscardLogger(), outPort, inPort)
	require.NoError(t, err)
	ln, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	return &reconnectPeer{s: s, ln: ln, rm: NewReconnectManager(s, testkit.DiscardLogger())}
}

// knows makes p trust q and dial q's listener.
func (p *reconnectPeer) knows(t *testing.T, q *reconnectPeer) {
	t.Helper()
	p.s.PeerPubKeys = &kbc.PeerKeys{X25519Public: q.s.OwnKeys.X25519Public, MlKemPublic: q.s.OwnKeys.MlKemPublic}
	fp, err := q.s.OwnKeys.Fingerprint()
	require.NoError(t, err)
	p.s.ExpectedPeerFingerprint = fp
	p.rm.CachedPeerIP = "127.0.0.1"
	p.rm.CachedPeerPort = q.ln.Addr().(*net.TCPAddr).Port
}

// acceptWithin makes p's accept window w, whatever the manager asks for.
func (p *reconnectPeer) acceptWithin(w time.Duration) {
	p.rm.AcceptConn = func(time.Duration) (net.Conn, error) {
		_ = p.ln.SetDeadline(time.Now().Add(w))
		return p.ln.Accept()
	}
}

func sameTCPConn(a, b net.Conn) bool {
	return a != nil && b != nil &&
		a.LocalAddr().String() == b.RemoteAddr().String() &&
		a.RemoteAddr().String() == b.LocalAddr().String()
}

// The initiator's first attempt dials while the responder is not reconnecting
// yet (it waits on a transfer), gets no return leg and fails. The responder
// then joins while the second attempt runs. Each side's outbound leg must be
// the other side's inbound leg. Before: the first attempt left its leg open in
// the responder's accept queue, the responder took it, and the initiator wrote
// on a leg nobody read.
func TestReconnectDirect_LateResponderSkipsTheStaleLeg(t *testing.T) {
	initiator := newReconnectPeer(t, config.OutboundPort, config.InboundPort)
	responder := newReconnectPeer(t, config.OutboundPort+2, config.InboundPort+2)
	initiator.knows(t, responder)
	responder.knows(t, initiator)
	logger := testkit.DiscardLogger()

	initiator.acceptWithin(100 * time.Millisecond)
	err := initiator.rm.reconnectDirectInitiator(logger)
	require.ErrorContains(t, err, "accept inbound", "attempt 1 must fail: nobody dials back")

	initiator.acceptWithin(5 * time.Second)
	responder.acceptWithin(5 * time.Second)
	attempt2 := make(chan error, 1)
	go func() { attempt2 <- initiator.rm.reconnectDirectInitiator(logger) }()
	require.NoError(t, responder.rm.reconnectDirectResponder(logger))
	require.NoError(t, <-attempt2)

	require.True(t, sameTCPConn(initiator.s.OutboundConn(), responder.s.InboundConn()),
		"the initiator writes on a leg the responder does not read: out %v->%v, in %v<-%v",
		initiator.s.OutboundConn().LocalAddr(), initiator.s.OutboundConn().RemoteAddr(),
		responder.s.InboundConn().LocalAddr(), responder.s.InboundConn().RemoteAddr())
	require.True(t, sameTCPConn(responder.s.OutboundConn(), initiator.s.InboundConn()),
		"the responder writes on a leg the initiator does not read")
}

// A failed attempt leaves nothing open: the leg it dialed is closed, so the
// responder's accept queue holds no live leg of a dead attempt.
func TestReconnectDirect_FailedAttemptClosesItsDialedLeg(t *testing.T) {
	initiator := newReconnectPeer(t, config.OutboundPort, config.InboundPort)
	responder := newReconnectPeer(t, config.OutboundPort+2, config.InboundPort+2)
	initiator.knows(t, responder)
	initiator.acceptWithin(100 * time.Millisecond)

	require.Error(t, initiator.rm.reconnectDirectInitiator(testkit.DiscardLogger()))
	require.Nil(t, initiator.s.OutboundConn(), "the dialed leg is off the session")

	_ = responder.ln.SetDeadline(time.Now().Add(2 * time.Second))
	queued, err := responder.ln.Accept()
	require.NoError(t, err, "the dialed leg reached the responder's queue")
	defer queued.Close()
	_, err = readFrame(t, queued)
	require.NoError(t, err, "its handshake is still queued")
	require.True(t, legClosedByPeer(queued), "and the initiator closed it")
}

// readFrame reads one length-prefixed handshake frame.
func readFrame(t *testing.T, c net.Conn) ([]byte, error) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	defer func() { _ = c.SetReadDeadline(time.Time{}) }()
	var n [4]byte
	if _, err := readFull(c, n[:]); err != nil {
		return nil, err
	}
	size := int(n[0])<<24 | int(n[1])<<16 | int(n[2])<<8 | int(n[3])
	require.Less(t, size, 1<<16, "frame size "+strconv.Itoa(size))
	b := make([]byte, size)
	_, err := readFull(c, b)
	return b, err
}

func readFull(c net.Conn, b []byte) (int, error) {
	got := 0
	for got < len(b) {
		n, err := c.Read(b[got:])
		got += n
		if err != nil {
			return got, err
		}
	}
	return got, nil
}
