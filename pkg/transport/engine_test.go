// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build darwin && !ios && cgo

package transport

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
)

// echo serves every accepted conn by copying its bytes back.
func echo(t *testing.T, ln net.Listener) {
	t.Helper()
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}()
		}
	}()
}

func roundTrip(t *testing.T, c net.Conn, msg string) {
	t.Helper()
	if _, err := c.Write([]byte(msg)); err != nil {
		t.Fatalf("write: %v", err)
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(c, buf); err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(buf) != msg {
		t.Fatalf("echo: got %q, want %q", buf, msg)
	}
}

func dialCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// On a Mac the lane dials through Network.framework: our quic-go listener's
// ECDSA certificate lets it in, the dial time stands in for the round trip,
// and Migrate is a no-op the stream survives.
func TestDial_TakesNetworkFrameworkOnAMac(t *testing.T) {
	ln, err := QUIC().Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	echo(t, ln)
	mc, err := DialQUICMigratable(dialCtx(t), ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer mc.Close()
	if mc.qconn != nil {
		t.Fatal("the dial went through quic-go, want Network.framework")
	}
	// The round trip is the handshake's own, from Network.framework's report:
	// on loopback well under the 15 ms line the miss lane uses. (The dial time
	// ran past 15 ms in a daemon starting up and sent misses to QUIC.)
	hr, ok := mc.Conn.(interface{ HandshakeRTT() (time.Duration, bool) }).HandshakeRTT()
	if !ok {
		t.Fatal("Network.framework reported no handshake round trip")
	}
	if got := mc.SmoothedRTT(); got != hr || got <= 0 || got >= 15*time.Millisecond {
		t.Fatalf("SmoothedRTT %v, want the handshake's %v, above 0 and under 15 ms", got, hr)
	}
	roundTrip(t, mc, "before")
	if _, _, err := mc.Migrate(dialCtx(t)); err != nil {
		t.Fatalf("Migrate on Network.framework: %v", err)
	}
	roundTrip(t, mc, "after")
}

// A listener that still presents Ed25519 (a peer from before 0.6.0) is refused
// by Network.framework; the same dial then connects through quic-go.
func TestDial_FallsBackToQuicGoForAnEd25519Listener(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := x509.Certificate{SerialNumber: big.NewInt(1)}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, priv.Public(), priv)
	if err != nil {
		t.Fatal(err)
	}
	tlsConf := &tls.Config{MinVersion: tls.VersionTLS13, NextProtos: []string{alpnGRPCQUIC},
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: priv}}}
	ql, err := quic.ListenAddr("127.0.0.1:0", tlsConf, quicConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ql.Close() })
	go func() {
		for {
			conn, err := ql.Accept(context.Background())
			if err != nil {
				return
			}
			go func() {
				st, err := conn.AcceptStream(context.Background())
				if err != nil {
					return
				}
				defer st.Close()
				_, _ = io.Copy(st, st)
			}()
		}
	}()
	start := time.Now()
	mc, err := DialQUICMigratable(dialCtx(t), ql.Addr().String())
	if err != nil {
		t.Fatalf("no fallback: %v", err)
	}
	defer mc.Close()
	if mc.qconn == nil {
		t.Fatal("Network.framework took an Ed25519 certificate: the fallback is not needed, update the notes")
	}
	roundTrip(t, mc, "an older peer")
	t.Logf("fell back to quic-go after %v", time.Since(start).Round(time.Millisecond))
}

// The lane listens on quic-go even on a Mac, so a quic-go peer migrates toward
// it without a drop: Network.framework's server ignores that peer's path probe.
func TestListen_StaysOnQuicGoSoAPeerCanMigrate(t *testing.T) {
	ln, err := QUIC().Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if kind := fmt.Sprintf("%T", ln); strings.Contains(kind, "nwquic") {
		t.Fatalf("the lane listens on %s; a quic-go peer cannot migrate toward it", kind)
	}
	echo(t, ln)
	mc, err := dialQUICGo(dialCtx(t), ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer mc.Close()
	roundTrip(t, mc, "before")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := mc.Migrate(ctx); err != nil {
		t.Fatalf("a quic-go peer could not migrate toward the listener: %v", err)
	}
	roundTrip(t, mc, "after")
}

// KD_QUIC_ENGINE=go dials with quic-go (tests, support).
func TestEngine_GoOverrideForcesQuicGo(t *testing.T) {
	t.Setenv("KD_QUIC_ENGINE", "go")
	ln, err := QUIC().Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	echo(t, ln)
	mc, err := DialQUICMigratable(dialCtx(t), ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer mc.Close()
	if mc.qconn == nil {
		t.Fatal("the dial went through Network.framework with the override")
	}
	roundTrip(t, mc, "forced")
}
