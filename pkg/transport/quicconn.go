// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

// ABOUTME: quicConn adapts one QUIC stream plus its owning connection to net.Conn,
// ABOUTME: so gRPC runs over QUIC unmodified. Lanes on one connection share it.

package transport

import (
	"net"
	"sync"

	"github.com/quic-go/quic-go"
)

// sharedQUIC counts the lanes open on one QUIC connection. The connection
// closes when its last lane closes. A new lane can so open on a connection
// whose congestion window has grown, while the lane before it finishes.
type sharedQUIC struct {
	conn *quic.Conn

	mu     sync.Mutex
	lanes  int
	closed bool
	onLast func() // Runs once the connection closed: the dialer's sockets.
}

// acquire counts one more lane. False once the connection closed.
func (s *sharedQUIC) acquire() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.lanes++
	return true
}

// release ends one lane. The last one closes the connection.
func (s *sharedQUIC) release() error {
	s.mu.Lock()
	s.lanes--
	last := s.lanes <= 0 && !s.closed
	if last {
		s.closed = true
	}
	onLast := s.onLast
	s.mu.Unlock()
	if !last {
		return nil
	}
	err := s.conn.CloseWithError(0, "")
	if onLast != nil {
		onLast()
	}
	return err
}

// quicConn adapts one QUIC bidi stream to net.Conn so gRPC runs over QUIC
// unmodified. Each lane is one stream; closing the last lane of a
// connection tears the connection down.
type quicConn struct {
	*quic.Stream
	shared *sharedQUIC

	closeOnce sync.Once
	closeErr  error
}

// newQUICConn wraps a stream and its owning connection as a net.Conn, the
// connection's only lane.
func newQUICConn(conn *quic.Conn, stream *quic.Stream) net.Conn {
	return &quicConn{Stream: stream, shared: &sharedQUIC{conn: conn, lanes: 1}}
}

func (c *quicConn) LocalAddr() net.Addr  { return c.shared.conn.LocalAddr() }
func (c *quicConn) RemoteAddr() net.Addr { return c.shared.conn.RemoteAddr() }

// Close ends this lane, and the QUIC connection with its last lane. It uses
// CancelWrite/CancelRead rather than Stream.Close: Stream.Close is a graceful
// FIN that quic-go forbids concurrently with Write, and gRPC's loopyWriter can
// be mid-Write (blocked on flow control) during teardown, which would deadlock
// Server.Stop. CancelWrite (RESET_STREAM) is safe against a concurrent Write
// and unblocks it. A second Close does nothing: one lane, one release.
func (c *quicConn) Close() error {
	c.closeOnce.Do(func() {
		c.CancelRead(0)  // STOP_SENDING
		c.CancelWrite(0) // RESET_STREAM
		c.closeErr = c.shared.release()
	})
	return c.closeErr
}
