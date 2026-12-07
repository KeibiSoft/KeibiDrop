// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"context"
	"io"
	"net"
	"net/url"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/stretchr/testify/require"
)

// A listener that takes the key exchange and never answers ends the join within
// localKeyExchangeWait. The person's decision after the keys has no such bound.
func TestJoinLocalKeyExchange_AListenerThatNeverAnswersTimesOut(t *testing.T) {
	testkit.Swap(t, localKeyExchangeWait, 300*time.Millisecond)

	silent, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = silent.Close() })
	go func() {
		for {
			c, err := silent.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(io.Discard, c) }() // reads, never answers
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	relay, err := url.Parse("http://127.0.0.1:1") // local mode never calls it
	require.NoError(t, err)
	in, out := freePeerPort(t, 26680, 26719), freePeerPort(t, 26720, 26759)
	bob, err := NewKeibiDropWithIP(ctx, testkit.DiscardLogger(), false, relay, in, out, t.TempDir(), t.TempDir(), false, false, "::1")
	require.NoError(t, err)
	t.Cleanup(bob.Shutdown)
	bob.IsLocalMode = true

	var joinErr error
	require.NoError(t, testkit.Within(10*localKeyExchangeWait.Load(), "the join on a listener that never answers", func() error {
		_, joinErr = bob.joinLocalKeyExchange(testkit.DiscardLogger(), silent.Addr().String())
		return nil
	}))
	require.Error(t, joinErr, "a listener that never answers is not a pairing")
	require.Contains(t, joinErr.Error(), "timeout", "the error says the friend did not answer in time")
}
