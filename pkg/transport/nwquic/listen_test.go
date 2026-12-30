// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build darwin && !ios && cgo

package nwquic

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
)

// The listener hands over exactly one connection per stream the peer opens,
// and it carries that stream's bytes. The plain connection handler also
// delivered the QUIC connection itself first, which never carries a byte.
func TestListen_OneConnectionPerStream(t *testing.T) {
	ln, err := Listen("127.0.0.1:0", alpn)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	qc, err := quic.DialAddr(ctx, fmt.Sprintf("127.0.0.1:%d", ln.Addr().(*net.UDPAddr).Port),
		&tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true, NextProtos: []string{alpn}}, quicConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer qc.CloseWithError(0, "")
	st, err := qc.OpenStreamSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Write([]byte{0x42}); err != nil {
		t.Fatal(err)
	}
	got := make(chan net.Conn, 4)
	go func() {
		for i := 0; i < 3; i++ {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			got <- c
		}
	}()
	var accepted []net.Conn
	deadline := time.After(2 * time.Second)
collect:
	for {
		select {
		case c := <-got:
			accepted = append(accepted, c)
		case <-deadline:
			break collect
		}
	}
	if len(accepted) != 1 {
		t.Fatalf("accepted %d connections for one stream, want 1", len(accepted))
	}
	_ = accepted[0].SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 8)
	n, err := accepted[0].Read(buf)
	if err != nil || n != 1 || buf[0] != 0x42 {
		t.Fatalf("the accepted connection read %d bytes %x, err %v; want the stream's 42", n, buf[:n], err)
	}
}
