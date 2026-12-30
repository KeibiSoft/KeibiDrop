// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build darwin && !ios && cgo

package nwquic

import (
	"context"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
)

// slowLine carries one client's packets to a server and back, each after delay,
// and loses what the client sends while lose is set.
type slowLine struct {
	front, back *net.UDPConn
	client      atomic.Pointer[net.UDPAddr]
	lose        atomic.Bool
	lost        atomic.Int64 // bytes
}

func newSlowLine(t *testing.T, server net.Addr, delay time.Duration) *slowLine {
	t.Helper()
	front, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	back, err := net.DialUDP("udp4", nil, server.(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	l := &slowLine{front: front, back: back}
	t.Cleanup(func() { _ = front.Close(); _ = back.Close() })
	later := func(b []byte, send func([]byte)) {
		p := append([]byte(nil), b...)
		time.AfterFunc(delay, func() { send(p) })
	}
	go func() {
		for b := make([]byte, 1<<16); ; {
			n, from, err := front.ReadFromUDP(b)
			if err != nil {
				return
			}
			l.client.Store(from)
			if l.lose.Load() {
				l.lost.Add(int64(n))
				continue
			}
			later(b[:n], func(p []byte) { _, _ = back.Write(p) })
		}
	}()
	go func() {
		for b := make([]byte, 1<<16); ; {
			n, err := back.Read(b)
			if err != nil {
				return
			}
			later(b[:n], func(p []byte) { _, _ = front.WriteToUDP(p, l.client.Load()) })
		}
	}()
	return l
}

// The first message after a dial arrives also when its packet is lost and
// nothing follows it.
func TestDial_ALostFirstMessageIsSentAgain(t *testing.T) {
	srv := newQServer(t, false)
	line := newSlowLine(t, srv.ln.Addr(), 30*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := Dial(ctx, line.front.LocalAddr().String(), alpn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	message := make([]byte, 600)
	line.lose.Store(true)
	if _, err := c.Write(message); err != nil {
		t.Fatal(err)
	}
	testkit.Eventually(t, 5*time.Second, time.Millisecond, func() bool { return line.lost.Load() >= int64(len(message)) }, "the message to get lost")
	line.lose.Store(false)
	start := time.Now()
	select {
	case s := <-srv.streams:
		_ = s.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.ReadFull(s, make([]byte, len(message))); err != nil {
			t.Fatalf("the message came only in part: %v", err)
		}
		t.Logf("sent again within %v", time.Since(start).Round(10*time.Millisecond))
	case <-time.After(5 * time.Second):
		t.Fatal("the message was lost and never sent again")
	}
}
