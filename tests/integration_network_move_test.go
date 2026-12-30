// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package tests

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A network move on one side: the old path dies and the engine is told. The
// side that moved hands the session to the reconnect manager at once, not after
// its heartbeat gives up, and the new session carries data.
func TestNetworkMove_ReconnectsAtOnceAndCarriesData(t *testing.T) {
	if testing.Short() {
		t.Skip("network move reconnect skipped in short mode")
	}
	tp := SetupPeerPair(t, false)
	requireResilienceReady(t, tp)
	// The friend notices the dead path through one failed heartbeat. In the
	// field the moved side's announce tells it at once when the QUIC lane
	// survives.
	tp.Bob.HealthMonitor.MaxFailures = 1

	var mu sync.Mutex
	var aliceReasons []string
	aliceLost := make(chan struct{}, 8)
	aliceBack := make(chan struct{}, 8)
	bobBack := make(chan struct{}, 8)
	tp.Alice.OnEvent = func(ev string) {
		switch {
		case strings.HasPrefix(ev, "reconnecting:"):
			mu.Lock()
			aliceReasons = append(aliceReasons, ev)
			mu.Unlock()
			if ev == "reconnecting:network_change" {
				select {
				case aliceLost <- struct{}{}:
				default:
				}
			}
		case strings.HasPrefix(ev, "reconnected:"):
			select {
			case aliceBack <- struct{}{}:
			default:
			}
		}
	}
	tp.Bob.OnEvent = func(ev string) {
		if strings.HasPrefix(ev, "reconnected:") {
			select {
			case bobBack <- struct{}{}:
			default:
			}
		}
	}

	rekeyRoundTrip(t, tp.Bob, tp.BobSaveDir, tp.Alice, tp.AliceSaveDir,
		"before-move.bin", []byte("bytes before the move"))

	// The move: Alice's sockets die, then the engine hears of it.
	sess := tp.Alice.KDSvc.Session.Session
	require.NotNil(t, sess)
	if sess.Inbound != nil {
		_ = sess.Inbound.Close()
	}
	if sess.Outbound != nil {
		_ = sess.Outbound.Close()
	}
	moved := time.Now()
	tp.Alice.NetworkMoved()

	waitEvent(t, aliceLost, 6*time.Second, "alice reconnecting:network_change")
	noticed := time.Since(moved)
	mu.Lock()
	first := aliceReasons[0]
	mu.Unlock()
	require.Equal(t, "reconnecting:network_change", first, "the move, not the heartbeat, started the reconnect")

	waitEvent(t, aliceBack, 60*time.Second, "alice reconnected")
	waitEvent(t, bobBack, 60*time.Second, "bob reconnected")
	back := time.Since(moved)

	rekeyRoundTrip(t, tp.Bob, tp.BobSaveDir, tp.Alice, tp.AliceSaveDir,
		"after-move.bin", []byte("bytes after the move prove the new session carries data"))
	t.Logf("network move: noticed in %s, both sides back in %s, data flows after", noticed, back)
}
