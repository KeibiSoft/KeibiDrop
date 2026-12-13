// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"sync"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	"github.com/stretchr/testify/require"
)

// With no friend's code, the wait says so at once instead of sitting silent
// for up to Timeout; a cancel still ends it.
func TestWaitForPeerFingerprint_SaysItWaitsForTheCode(t *testing.T) {
	kd := &KeibiDrop{logger: quietLogger(), session: &session.Session{}}
	var mu sync.Mutex
	var events []string
	kd.OnEvent = func(e string) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}
	done := testkit.Go(kd.waitForPeerFingerprint)

	testkit.Eventually(t, 2*time.Second, 10*time.Millisecond, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(events) > 0
	}, "the first connect status")
	mu.Lock()
	first := events[0]
	mu.Unlock()
	require.Equal(t, "connect_status:"+waitingForPeerCode, first)
	require.Equal(t, waitingForPeerCode, kd.connectStatusText())

	kd.connectCancelled.Store(true)
	require.ErrorIs(t, testkit.Within(3*time.Second, "a cancel ends the wait", done), ErrConnectCancelled)
}

// A code already known: no status, the wait returns at once.
func TestWaitForPeerFingerprint_KnownCodeIsSilent(t *testing.T) {
	kd := &KeibiDrop{logger: quietLogger(), session: &session.Session{ExpectedPeerFingerprint: "friend"}}
	var events []string
	kd.OnEvent = func(e string) { events = append(events, e) }
	require.NoError(t, kd.waitForPeerFingerprint())
	require.Empty(t, events)
}
