// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build darwin && !ios && cgo

package nwquic

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/net/nettest"
)

const alpn = "kd-grpc-quic"

func quicConfig() *quic.Config {
	return &quic.Config{
		MaxIdleTimeout:                 20 * time.Second,
		KeepAlivePeriod:                5 * time.Second,
		InitialStreamReceiveWindow:     1 << 20,
		MaxStreamReceiveWindow:         16 << 20,
		InitialConnectionReceiveWindow: 1 << 20,
		MaxConnectionReceiveWindow:     32 << 20,
	}
}

func serverTLS(t *testing.T, ed bool) *tls.Config {
	t.Helper()
	tmpl := x509.Certificate{SerialNumber: big.NewInt(1)}
	var cert tls.Certificate
	if ed {
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, priv.Public(), priv)
		if err != nil {
			t.Fatal(err)
		}
		cert = tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}
	} else {
		priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
		if err != nil {
			t.Fatal(err)
		}
		cert = tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}
	}
	return &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}, NextProtos: []string{alpn}}
}

// streamConn is a quic-go stream as a net.Conn, the peer the tests pair with.
type streamConn struct {
	*quic.Stream
	conn *quic.Conn
}

func (s *streamConn) LocalAddr() net.Addr  { return s.conn.LocalAddr() }
func (s *streamConn) RemoteAddr() net.Addr { return s.conn.RemoteAddr() }
func (s *streamConn) Close() error {
	// The peer's cancel may already have reset the stream; the helper's own
	// close error is not what the suite tests.
	s.CancelRead(0)
	_ = s.Stream.Close()
	return nil
}

type qServer struct {
	ln      *quic.Listener
	streams chan net.Conn
}

func newQServer(t *testing.T, ed bool) *qServer {
	t.Helper()
	ln, err := quic.ListenAddr("127.0.0.1:0", serverTLS(t, ed), quicConfig())
	if err != nil {
		t.Fatal(err)
	}
	s := &qServer{ln: ln, streams: make(chan net.Conn, 16)}
	go func() {
		for {
			conn, err := ln.Accept(context.Background())
			if err != nil {
				return
			}
			go func() {
				st, err := conn.AcceptStream(context.Background())
				if err != nil {
					return
				}
				s.streams <- &streamConn{Stream: st, conn: conn}
			}()
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return s
}

// pipeNWClient pairs a Network.framework client stream (c1) with the quic-go
// server's end of it (c2).
func pipeNWClient(srv *qServer) nettest.MakePipe {
	return func() (net.Conn, net.Conn, func(), error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c1, err := Dial(ctx, srv.ln.Addr().String(), alpn)
		if err != nil {
			return nil, nil, nil, err
		}
		if _, err := c1.Write([]byte{0x42}); err != nil {
			return nil, nil, nil, err
		}
		var c2 net.Conn
		select {
		case c2 = <-srv.streams:
		case <-ctx.Done():
			return nil, nil, nil, errors.New("the server saw no stream")
		}
		var one [1]byte
		if _, err := io.ReadFull(c2, one[:]); err != nil {
			return nil, nil, nil, err
		}
		return c1, c2, func() { _ = c1.Close(); _ = c2.Close() }, nil
	}
}

// pipeNWListener pairs a stream the Network.framework listener accepted (c1)
// with the quic-go client's end of it (c2).
func pipeNWListener(ln net.Listener) nettest.MakePipe {
	return func() (net.Conn, net.Conn, func(), error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		qc, err := quic.DialAddr(ctx, fmt.Sprintf("127.0.0.1:%d", ln.Addr().(*net.UDPAddr).Port),
			&tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true, NextProtos: []string{alpn}}, quicConfig())
		if err != nil {
			return nil, nil, nil, err
		}
		st, err := qc.OpenStreamSync(ctx)
		if err != nil {
			return nil, nil, nil, err
		}
		c2 := &streamConn{Stream: st, conn: qc}
		if _, err := c2.Write([]byte{0x42}); err != nil {
			return nil, nil, nil, err
		}
		type res struct {
			c   net.Conn
			err error
		}
		got := make(chan res, 1)
		go func() { c, err := ln.Accept(); got <- res{c, err} }()
		var c1 net.Conn
		select {
		case r := <-got:
			if r.err != nil {
				return nil, nil, nil, r.err
			}
			c1 = r.c
		case <-ctx.Done():
			return nil, nil, nil, errors.New("the listener accepted nothing")
		}
		var one [1]byte
		if _, err := io.ReadFull(c1, one[:]); err != nil {
			return nil, nil, nil, err
		}
		return c1, c2, func() { _ = c1.Close(); _ = c2.Close(); _ = qc.CloseWithError(0, "") }, nil
	}
}

// The Go net.Conn conformance suite, on a client stream.
func TestConn_ClientConformsToNetConn(t *testing.T) {
	nettest.TestConn(t, pipeNWClient(newQServer(t, false)))
}

// The same suite on a stream the listener accepted.
func TestConn_AcceptedConformsToNetConn(t *testing.T) {
	ln, err := Listen("127.0.0.1:0", alpn)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	nettest.TestConn(t, pipeNWListener(ln))
}

// A read that times out keeps its receive outstanding: bytes that arrive later
// come out of the next read, none lost.
func TestRead_ATimeoutLosesNoBytes(t *testing.T) {
	c1, c2, stop, err := pipeNWClient(newQServer(t, false))()
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	_ = c1.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	buf := make([]byte, 16)
	if _, err := c1.Read(buf); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("read before any bytes: %v, want a deadline error", err)
	}
	if _, err := c2.Write([]byte("after the timeout")); err != nil {
		t.Fatal(err)
	}
	_ = c1.SetReadDeadline(time.Time{})
	got := make([]byte, len("after the timeout"))
	if _, err := io.ReadFull(c1, got); err != nil {
		t.Fatal(err)
	}
	if string(got) != "after the timeout" {
		t.Fatalf("got %q", got)
	}
}

// Many megabytes each way arrive whole and in order.
func TestConn_BulkBothWays(t *testing.T) {
	c1, c2, stop, err := pipeNWClient(newQServer(t, false))()
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	for _, dir := range []struct {
		name     string
		from, to net.Conn
	}{{"client to server", c1, c2}, {"server to client", c2, c1}} {
		want := make([]byte, 24<<20)
		_, _ = rand.Read(want)
		errc := make(chan error, 1)
		go func() { _, err := dir.from.Write(want); errc <- err }()
		got := make([]byte, len(want))
		if _, err := io.ReadFull(dir.to, got); err != nil {
			t.Fatalf("%s: %v", dir.name, err)
		}
		if err := <-errc; err != nil {
			t.Fatalf("%s write: %v", dir.name, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("%s: bytes differ", dir.name)
		}
	}
}

// Network.framework refuses the Ed25519 certificate the lane used up to 0.6.0:
// the dial must end with an error at its deadline, never hang, so the lane can
// fall back to quic-go for an older listener.
func TestDial_AnEd25519ListenerFailsCleanly(t *testing.T) {
	srv := newQServer(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := time.Now()
	c, err := Dial(ctx, srv.ln.Addr().String(), alpn)
	if err == nil {
		c.Close()
		t.Fatal("Network.framework accepted an Ed25519 certificate: the fallback is not needed, update the notes")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("the failed dial took %v", d)
	}
	t.Logf("dial to an Ed25519 listener: %v after %v", err, time.Since(start).Round(time.Millisecond))
}

// The C callbacks keep a connection alive until their last use. A C test hook
// pauses the state handler's final call and a receive completion while Close
// frees from Go: a plain close, then one with a receive in flight.
func TestClose_CallbacksAfterTheFreeTouchNoFreedMemory(t *testing.T) {
	srv := newQServer(t, false)
	go func() {
		for c := range srv.streams {
			go func(c net.Conn) { _, _ = io.Copy(io.Discard, c); _ = c.Close() }(c)
		}
	}()
	setCallbackDelayForTest(30 * time.Millisecond)
	defer setCallbackDelayForTest(0)
	for _, leaveAReceive := range []bool{false, true} {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		c, err := Dial(ctx, srv.ln.Addr().String(), alpn)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Write([]byte{0x42}); err != nil {
			t.Fatal(err)
		}
		if leaveAReceive {
			_ = c.SetReadDeadline(time.Now().Add(time.Millisecond))
			if _, err := c.Read(make([]byte, 8)); !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("read: %v, want a timeout that leaves its receive in flight", err)
			}
		}
		before := passedDelaysForTest()
		_ = c.Close()
		// Wait until the paused callbacks ran past their last use of the
		// connection; with the old free order the binary dies here.
		deadline := time.Now().Add(5 * time.Second)
		for passedDelaysForTest() == before {
			if time.Now().After(deadline) {
				t.Fatal("the callbacks never got past their pause")
			}
			runtime.Gosched()
		}
	}
}
