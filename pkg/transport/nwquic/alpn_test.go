// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build darwin && !ios && cgo

package nwquic

import (
	"context"
	"testing"
	"time"
)

// Every dial and listen frees the copy of the ALPN the C layer hands to
// Network.framework. The dials still agree on the ALPN with a quic-go server,
// so the options kept a copy of their own.
func TestALPNCopies_DialAndListenFreeTheirs(t *testing.T) {
	srv := newQServer(t, false)
	before := alpnCopiesLiveForTest()
	for range 3 {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		c, err := Dial(ctx, srv.ln.Addr().String(), alpn)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		_ = c.Close()
		ln, err := Listen("127.0.0.1:0", alpn)
		if err != nil {
			t.Fatal(err)
		}
		_ = ln.Close()
	}
	if left := alpnCopiesLiveForTest() - before; left != 0 {
		t.Fatalf("3 dials and 3 listens left %d ALPN copies behind", left)
	}
}
