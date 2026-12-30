// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package session

import (
	"net"
	"testing"

	kbc "github.com/KeibiSoft/KeibiDrop/pkg/crypto"
)

// BenchmarkSecureConn_Read decrypts 16 KiB records from a pipe, the shape of a
// transfer: the read path every byte of a session takes.
func BenchmarkSecureConn_Read(b *testing.B) {
	// A fresh key per run: the runner calls this function more than once, and a second
	// writer on one key refuses to write (ErrWriteKeyReused).
	key := benchFoldKey(b)
	near, far := net.Pipe()
	defer near.Close()
	defer far.Close()
	w := NewSecureConn(near, key, kbc.CipherChaCha20, NoncePrefixOutbound)
	r := NewSecureConn(far, key, kbc.CipherChaCha20, NoncePrefixInbound)
	benchRead(b, w, r)
}

// BenchmarkLaneConn_Read is the same read path on a salted QUIC lane conn pair. Only the
// first frame differs (it carries the salt header), so it must match BenchmarkSecureConn_Read.
func BenchmarkLaneConn_Read(b *testing.B) {
	laneKey := benchFoldKey(b)
	near, far := net.Pipe()
	defer near.Close()
	defer far.Close()
	w, err := NewLaneConn(near, laneKey, kbc.CipherChaCha20, NoncePrefixOutbound)
	if err != nil {
		b.Fatal(err)
	}
	r, err := NewLaneConn(far, laneKey, kbc.CipherChaCha20, NoncePrefixInbound)
	if err != nil {
		b.Fatal(err)
	}
	benchRead(b, w, r)
}

// BenchmarkAcceptorSalted_Read reads what a salted acceptor writes, as a dialer does on
// every handshaken conn with a current friend.
func BenchmarkAcceptorSalted_Read(b *testing.B) {
	kek := benchFoldKey(b)
	near, far := net.Pipe()
	defer near.Close()
	defer far.Close()
	w, err := newAcceptorSaltedConn(near, kek, kbc.CipherChaCha20, nil)
	if err != nil {
		b.Fatal(err)
	}
	r := newDialerConn(far, kek, kbc.CipherChaCha20)
	benchRead(b, w, r)
}

func benchRead(b *testing.B, w, r *SecureConn) {
	b.Helper()
	msg := make([]byte, 16<<10)
	buf := make([]byte, 16<<10)
	go func() {
		for i := 0; i < b.N; i++ {
			if _, err := w.Write(msg); err != nil {
				return
			}
		}
	}()
	b.SetBytes(int64(len(msg)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got := 0
		for got < len(msg) {
			n, err := r.Read(buf[got:])
			if err != nil {
				b.Fatal(err)
			}
			got += n
		}
	}
}
