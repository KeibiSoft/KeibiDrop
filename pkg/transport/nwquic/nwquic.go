// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
// ABOUTME: One QUIC stream over Apple's Network.framework as a net.Conn, and a
// ABOUTME: net.Listener for such streams, behind a small C layer (shim.c).

//go:build darwin && !ios && cgo

// Package nwquic carries one QUIC stream over Apple's Network.framework as a
// net.Conn and accepts such streams as a net.Listener. Its certificates carry
// no trust: the layer above authenticates.
package nwquic

/*
#cgo CFLAGS: -fblocks -Wall -Wno-unused-parameter
#cgo LDFLAGS: -framework Network -framework Security -framework CoreFoundation
#include <stdlib.h>
#include "shim.h"
*/
import "C"

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
)

// DefaultDialTimeout bounds a dial whose context has no deadline. A peer whose
// certificate Network.framework refuses (Ed25519, a 0.5.1 listener) leaves the
// connection waiting, so a caller falls back to quic-go after this long.
const DefaultDialTimeout = 10 * time.Second

// Conn is one QUIC stream on Network.framework.
type Conn struct {
	mu        sync.RWMutex // read-held around every call into C, write-held to free it
	c         *C.nwq_conn
	closed    atomic.Bool
	closeOnce sync.Once
	rdl, wdl  atomic.Int64 // read and write deadlines, UnixNano; 0 = none
	laddr     net.Addr
	raddr     net.Addr
}

var _ net.Conn = (*Conn)(nil)

// Available reports whether this build carries the Network.framework engine.
func Available() bool { return true }

// Dial opens a QUIC connection to addr with alpn and returns its first stream.
func Dial(ctx context.Context, addr, alpn string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	timeout := DefaultDialTimeout
	if dl, ok := ctx.Deadline(); ok {
		timeout = time.Until(dl)
		if timeout <= 0 {
			return nil, context.DeadlineExceeded
		}
	}
	h, p, a := C.CString(host), C.CString(port), C.CString(alpn)
	defer C.free(unsafe.Pointer(h))
	defer C.free(unsafe.Pointer(p))
	defer C.free(unsafe.Pointer(a))
	var errbuf [256]C.char
	c := C.nwq_dial(h, p, a, C.long(timeout.Milliseconds()), &errbuf[0], C.size_t(len(errbuf)))
	if c == nil {
		return nil, fmt.Errorf("nwquic: dial %s: %s", addr, C.GoString(&errbuf[0]))
	}
	return newConn(c), nil
}

func newConn(c *C.nwq_conn) *Conn {
	conn := &Conn{c: c}
	conn.laddr = endpoint(c, true)
	conn.raddr = endpoint(c, false)
	return conn
}

func endpoint(c *C.nwq_conn, local bool) net.Addr {
	var host [128]C.char
	var port C.int
	var ok C.int
	if local {
		ok = C.nwq_local(c, &host[0], C.size_t(len(host)), &port)
	} else {
		ok = C.nwq_remote(c, &host[0], C.size_t(len(host)), &port)
	}
	if ok == 0 {
		return &net.UDPAddr{}
	}
	ip := net.ParseIP(C.GoString(&host[0]))
	return &net.UDPAddr{IP: ip, Port: int(port)}
}

// timeoutFor turns a deadline into the C timeout in milliseconds: -1 waits
// forever, 0 means the deadline has passed.
func timeoutFor(dl int64) (ms int64, expired bool) {
	if dl == 0 {
		return -1, false
	}
	d := time.Until(time.Unix(0, dl))
	if d <= 0 {
		return 0, true
	}
	ms = d.Milliseconds()
	if ms == 0 {
		ms = 1
	}
	return ms, false
}

// Read reads from the stream. A read that times out leaves its receive
// outstanding, and the next read returns those bytes.
func (c *Conn) Read(b []byte) (int, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed.Load() {
		return 0, net.ErrClosed
	}
	if len(b) == 0 {
		return 0, nil
	}
	for {
		ms, expired := timeoutFor(c.rdl.Load())
		if expired {
			return 0, os.ErrDeadlineExceeded
		}
		r := C.nwq_read(c.c, unsafe.Pointer(&b[0]), C.size_t(len(b)), C.long(ms))
		switch {
		case r > 0:
			return int(r), nil
		case r == C.NWQ_EOF:
			return 0, io.EOF
		case r == C.NWQ_TIMEOUT, r == C.NWQ_WOKEN:
			if c.closed.Load() {
				C.nwq_wake(c.c) // pass the wake on to the next blocked reader
				return 0, net.ErrClosed
			}
			continue // the loop re-reads the deadline
		default:
			if c.closed.Load() {
				return 0, net.ErrClosed
			}
			return 0, errors.New("nwquic: read failed")
		}
	}
}

// Write returns once Network.framework took the bytes, or at the write
// deadline. It waits in slices, so a moved deadline or a close ends it; a write
// that times out leaves its bytes with the stream.
func (c *Conn) Write(b []byte) (int, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed.Load() {
		return 0, net.ErrClosed
	}
	if len(b) == 0 {
		return 0, nil
	}
	if _, expired := timeoutFor(c.wdl.Load()); expired {
		return 0, os.ErrDeadlineExceeded
	}
	s := C.nwq_send_start(c.c, unsafe.Pointer(&b[0]), C.size_t(len(b)))
	if s == nil {
		if c.closed.Load() {
			return 0, net.ErrClosed
		}
		return 0, errors.New("nwquic: write failed")
	}
	defer C.nwq_send_free(s)
	for {
		ms, expired := timeoutFor(c.wdl.Load())
		if expired {
			return 0, os.ErrDeadlineExceeded
		}
		if ms < 0 || ms > waitSlice {
			ms = waitSlice
		}
		switch C.nwq_send_wait(s, C.long(ms)) {
		case 1:
			return len(b), nil
		case 0:
			if c.closed.Load() {
				return 0, net.ErrClosed
			}
		default:
			if c.closed.Load() {
				return 0, net.ErrClosed
			}
			return 0, errors.New("nwquic: write failed")
		}
	}
}

// waitSlice bounds one wait in C, so a blocked write notices a moved deadline
// or a close within this long.
const waitSlice = 50

// Close cancels the connection: blocked reads and writes return, then the C
// side is freed once nothing can call back into it. It does not wait until
// the peer has what was written. The layer above confirms delivery.
func (c *Conn) Close() error {
	first := false
	c.closeOnce.Do(func() {
		first = true
		c.closed.Store(true)
		C.nwq_cancel(c.c)
		c.mu.Lock() // waits for the calls in flight, which the cancel ended
		C.nwq_free(c.c)
		c.c = nil
		c.mu.Unlock()
	})
	if !first {
		return net.ErrClosed
	}
	return nil
}

// NetworkFramework marks the engine for logs (transport.EngineOf).
func (c *Conn) NetworkFramework() bool { return true }

// HandshakeRTT is the QUIC handshake's round trip from Network.framework's
// report, false when there is none. The report counts whole milliseconds, so
// under 1 ms reads as 500 µs, never 0.
func (c *Conn) HandshakeRTT() (time.Duration, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed.Load() {
		return 0, false
	}
	ms := int64(C.nwq_handshake_rtt_ms(c.c))
	if ms < 0 {
		return 0, false
	}
	if ms == 0 {
		return 500 * time.Microsecond, true
	}
	return time.Duration(ms) * time.Millisecond, true
}

func (c *Conn) LocalAddr() net.Addr  { return c.laddr }
func (c *Conn) RemoteAddr() net.Addr { return c.raddr }

func (c *Conn) SetDeadline(t time.Time) error {
	if err := c.SetReadDeadline(t); err != nil {
		return err
	}
	return c.SetWriteDeadline(t)
}

func (c *Conn) SetReadDeadline(t time.Time) error {
	c.rdl.Store(unixNano(t))
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed.Load() {
		return net.ErrClosed
	}
	C.nwq_wake(c.c) // a blocked read re-reads the deadline
	return nil
}

func (c *Conn) SetWriteDeadline(t time.Time) error {
	if c.closed.Load() {
		return net.ErrClosed
	}
	c.wdl.Store(unixNano(t))
	return nil
}

func unixNano(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

// Listener accepts QUIC connections on Network.framework, one stream each. The
// lane does not listen with it: Network.framework's QUIC server does not answer
// a quic-go client's path probe, so that client could not migrate toward it.
type Listener struct {
	l      *C.nwq_listener
	addr   net.Addr
	closed atomic.Bool
}

var _ net.Listener = (*Listener)(nil)

// Listen listens on addr's port with alpn and a throwaway ECDSA P-256
// identity built in memory (no keychain).
func Listen(addr, alpn string) (net.Listener, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	der, x963, err := throwawayIdentity()
	if err != nil {
		return nil, err
	}
	bind := host
	if ip := net.ParseIP(host); ip != nil && ip.IsUnspecified() {
		bind = "" // "::" or "0.0.0.0": every interface
	}
	hs, p, a := C.CString(bind), C.CString(port), C.CString(alpn)
	defer C.free(unsafe.Pointer(hs))
	defer C.free(unsafe.Pointer(p))
	defer C.free(unsafe.Pointer(a))
	var errbuf [256]C.char
	l := C.nwq_listen(hs, p, a, unsafe.Pointer(&der[0]), C.size_t(len(der)), unsafe.Pointer(&x963[0]), C.size_t(len(x963)), &errbuf[0], C.size_t(len(errbuf)))
	if l == nil {
		return nil, fmt.Errorf("nwquic: listen %s: %s", addr, C.GoString(&errbuf[0]))
	}
	ip := net.ParseIP(host)
	return &Listener{l: l, addr: &net.UDPAddr{IP: ip, Port: int(C.nwq_listener_port(l))}}, nil
}

// throwawayIdentity makes a self-signed ECDSA P-256 certificate and its key in
// the X9.63 form SecKeyCreateWithData takes (04 || X || Y || D).
func throwawayIdentity() (der, x963 []byte, err error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	tmpl := x509.Certificate{SerialNumber: big.NewInt(1)}
	der, err = x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		return nil, nil, err
	}
	ek, err := priv.ECDH()
	if err != nil {
		return nil, nil, err
	}
	return der, append(ek.PublicKey().Bytes(), ek.Bytes()...), nil
}

// Accept waits for the next connection that is ready.
func (l *Listener) Accept() (net.Conn, error) {
	for {
		if l.closed.Load() {
			return nil, net.ErrClosed
		}
		c := C.nwq_accept(l.l, 250)
		if c != nil {
			return newConn(c), nil
		}
	}
}

// Close stops listening; connections already accepted stay up.
func (l *Listener) Close() error {
	if l.closed.Swap(true) {
		return net.ErrClosed
	}
	C.nwq_listener_cancel(l.l)
	return nil
}

func (l *Listener) Addr() net.Addr { return l.addr }

// NetworkFramework marks the engine for logs (transport.EngineOf).
func (l *Listener) NetworkFramework() bool { return true }

// Port is the port the listener got (useful with ":0").
func (l *Listener) Port() int { return int(C.nwq_listener_port(l.l)) }

// setCallbackDelayForTest makes the C callbacks pause where they still use a
// connection after waking a waiter (0 turns it off); passedDelaysForTest counts
// the callbacks that got past the pause. Tests only.
func setCallbackDelayForTest(d time.Duration) { C.nwq_test_set_delay(C.long(d.Microseconds())) }

func passedDelaysForTest() int64 { return int64(C.nwq_test_passed_delays()) }

// alpnCopiesLiveForTest counts the ALPN copies the C layer made for
// Network.framework and has not freed yet. Tests only.
func alpnCopiesLiveForTest() int64 { return int64(C.nwq_test_alpn_live()) }
