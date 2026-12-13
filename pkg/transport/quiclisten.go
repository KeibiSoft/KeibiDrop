// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

// ABOUTME: quicListener adapts a quic.Listener to net.Listener, accepting each
// ABOUTME: stream of a connection as one net.Conn without head-of-line blocking.

package transport

import (
	"context"
	"net"

	"github.com/quic-go/quic-go"
)

// quicListener adapts a *quic.Listener to net.Listener so grpc.Server.Serve can consume
// it. Each stream of an accepted QUIC connection is one net.Conn, a lane.
//
// Streams are accepted in a per-connection goroutine so a client that connects but
// stalls before opening its stream cannot head-of-line block Accept for other clients.
type quicListener struct {
	ln     *quic.Listener
	tr     *quic.Transport // owned; Close stops the transport
	udp    net.PacketConn  // the UDP socket; quic-go does not close a user-provided Conn, so Close does
	conns  chan net.Conn
	errc   chan error
	closed chan struct{}
}

func newQUICListener(ln *quic.Listener, tr *quic.Transport, udp net.PacketConn) net.Listener {
	l := &quicListener{
		ln:     ln,
		tr:     tr,
		udp:    udp,
		conns:  make(chan net.Conn),
		errc:   make(chan error, 1),
		closed: make(chan struct{}),
	}
	go l.acceptLoop()
	return l
}

func (l *quicListener) acceptLoop() {
	for {
		conn, err := l.ln.Accept(context.Background())
		if err != nil {
			select {
			case l.errc <- err:
			case <-l.closed:
			}
			return
		}
		go l.acceptLanes(conn)
	}
}

// acceptLanes hands every stream the peer opens on conn to Accept, each as a
// lane of its own: a friend opens its next lane on a connection that is
// already warm. The connection closes with its last lane, or when the peer
// opens no stream before the idle timeout.
func (l *quicListener) acceptLanes(conn *quic.Conn) {
	shared := &sharedQUIC{conn: conn}
	for {
		stream, err := conn.AcceptStream(context.Background())
		if err != nil {
			_ = conn.CloseWithError(0, "")
			return
		}
		if !shared.acquire() { // The last lane closed the connection meanwhile.
			stream.CancelRead(0)
			stream.CancelWrite(0)
			return
		}
		select {
		case l.conns <- &quicConn{Stream: stream, shared: shared}:
		case <-l.closed:
			_ = conn.CloseWithError(0, "")
			return
		}
	}
}

func (l *quicListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case err := <-l.errc:
		return nil, err
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *quicListener) Close() error {
	select {
	case <-l.closed:
	default:
		close(l.closed)
	}
	err := l.ln.Close()
	if l.tr != nil {
		_ = l.tr.Close() // stop the transport
	}
	if l.udp != nil {
		_ = l.udp.Close() // release the UDP socket so the port is immediately reusable
	}
	return err
}

func (l *quicListener) Addr() net.Addr { return l.ln.Addr() }
