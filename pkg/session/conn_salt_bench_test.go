// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

// ABOUTME: What the per-connection salt costs: conn setup (a salt, an HKDF, the guard) and the
// ABOUTME: first frame (36 more bytes). Both must stay small next to one network round trip.

package session

import (
	"testing"

	kbc "github.com/KeibiSoft/KeibiDrop/pkg/crypto"
)

// BenchmarkConnSetup_Plain builds an unsalted conn: the baseline (it still pays the guard).
func BenchmarkConnSetup_Plain(b *testing.B) {
	keys := benchKeys(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = NewSecureConn(&writeSink{}, keys[i], kbc.CipherChaCha20, NoncePrefixOutbound)
	}
}

// BenchmarkConnSetup_Lane builds a salted QUIC lane conn, the cost every lane dial and accept
// now pays: a 32-byte salt, one HKDF-SHA512, the guard.
func BenchmarkConnSetup_Lane(b *testing.B) {
	laneKey := benchFoldKey(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := NewLaneConn(&writeSink{}, laneKey, kbc.CipherChaCha20, NoncePrefixOutbound); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkConnSetup_AcceptorSalted builds the accepting side of a handshaken conn.
func BenchmarkConnSetup_AcceptorSalted(b *testing.B) {
	kek := benchFoldKey(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := newAcceptorSaltedConn(&writeSink{}, kek, kbc.CipherChaCha20, nil); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkFirstFrame_Lane is the first write of a lane conn, header included, against
// BenchmarkFirstFrame_Plain without one.
func BenchmarkFirstFrame_Lane(b *testing.B) {
	laneKey := benchFoldKey(b)
	conns := make([]*SecureConn, b.N)
	for i := range conns {
		sc, err := NewLaneConn(&writeSink{}, laneKey, kbc.CipherChaCha20, NoncePrefixOutbound)
		if err != nil {
			b.Fatal(err)
		}
		conns[i] = sc
	}
	msg := make([]byte, 64)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := conns[i].Write(msg); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkFirstFrame_Plain(b *testing.B) {
	keys := benchKeys(b)
	conns := make([]*SecureConn, b.N)
	for i := range conns {
		conns[i] = NewSecureConn(&writeSink{}, keys[i], kbc.CipherChaCha20, NoncePrefixOutbound)
	}
	msg := make([]byte, 64)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := conns[i].Write(msg); err != nil {
			b.Fatal(err)
		}
	}
}

// benchKeys returns b.N distinct keys, drawn before the timer starts.
func benchKeys(b *testing.B) [][]byte {
	b.Helper()
	keys := make([][]byte, b.N)
	for i := range keys {
		keys[i] = benchFoldKey(b)
	}
	return keys
}
