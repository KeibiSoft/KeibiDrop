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
	key := make([]byte, 32)
	near, far := net.Pipe()
	defer near.Close()
	defer far.Close()
	w := NewSecureConn(near, key, kbc.CipherChaCha20, NoncePrefixOutbound)
	r := NewSecureConn(far, key, kbc.CipherChaCha20, NoncePrefixInbound)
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
