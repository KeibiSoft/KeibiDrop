// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package identity

import (
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"testing"
)

// codeN is a peer code that differs for every n, past code's 256.
func codeN(n int) string {
	raw := make([]byte, 64)
	binary.BigEndian.PutUint32(raw, uint32(n)) //nolint:gosec // G115: small test index
	return base64.RawURLEncoding.EncodeToString(raw)
}

// What a connect pays for its handshake counter: the outgoing value is saved
// before the handshake leaves, which seals and writes the whole address book.
func BenchmarkNextHandshakeCounter(b *testing.B) {
	for _, n := range []int{10, 100, 1000} {
		b.Run(fmt.Sprintf("contacts=%d", n), func(b *testing.B) {
			ab, err := LoadAddressBook(b.TempDir(), newTestMasterKeySource(nil))
			if err != nil {
				b.Fatal(err)
			}
			for i := range n {
				if err := ab.Add(fmt.Sprintf("friend %d", i), codeN(i)); err != nil {
					b.Fatal(err)
				}
			}
			target := codeN(0)
			b.ResetTimer()
			for b.Loop() {
				if _, err := ab.NextHandshakeCounter(target); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
