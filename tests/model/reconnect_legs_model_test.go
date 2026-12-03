// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// A model of the direct reconnect in pkg/session/reconnect.go, in ticks of
// 100 ms. The initiator runs attempts: it dials (its handshake is one message,
// so the leg waits in the responder's accept queue), then waits one accept
// window for the return leg. The responder joins at some time, accepts the
// oldest queued leg and dials back. The pair is sound when the leg the
// initiator writes on is the leg the responder reads. Every join time is
// explored, for the old protocol (a failed attempt leaves its leg open) and
// the new one (a failed attempt closes its leg; the responder drops a leg
// whose close has reached it).
package model

import "testing"

type rcParams struct {
	window  int   // the initiator's accept window
	wait    int   // the initiator's pause before it dials
	backoff []int // before attempt i: backoff[min(i, len-1)]
	oneWay  int   // network delay, one way
	closes  bool  // the new protocol
}

// rcAttempt is the initiator's attempt: its leg reaches the responder at
// start+oneWay; its window is [start, end).
type rcAttempt struct{ start, end int }

type rcOutcome struct {
	crossed bool
	take    int // when the responder took its leg
	k       int // attempt of the leg the responder reads
	j       int // attempt whose leg the initiator writes on
}

func rcSchedule(p rcParams, until int) []rcAttempt {
	var att []rcAttempt
	s := p.backoff[0] + p.wait
	for i := 1; s < until; i++ {
		att = append(att, rcAttempt{s, s + p.window})
		s += p.window + p.backoff[min(i, len(p.backoff)-1)] + p.wait
	}
	return att
}

func rcRun(p rcParams, join int) rcOutcome {
	att := rcSchedule(p, join+4*p.window)
	// The responder takes the oldest queued leg, waiting for the next one
	// when none is queued. The new protocol drops a leg whose close (sent at
	// the attempt's end) has reached the responder.
	t, k := join, -1
	for i, a := range att {
		if arrive := a.start + p.oneWay; arrive > t {
			t = arrive
		}
		if p.closes && a.end+p.oneWay <= t {
			continue
		}
		k = i
		break
	}
	// The dial-back reaches the initiator one way later. Inside a window,
	// that attempt accepts it. In a gap, it waits in the queue: the next
	// attempt dials its own leg, then accepts the queued dial-back.
	back, j := t+p.oneWay, -1
	for i, a := range att {
		if back < a.end {
			j = i
			break
		}
	}
	return rcOutcome{crossed: j != k, take: t, k: k, j: j}
}

func rcParamsFor(oneWay int, closes bool) rcParams {
	return rcParams{window: 300, wait: 10, backoff: []int{0, 20, 40, 80, 160, 300}, oneWay: oneWay, closes: closes}
}

// The old protocol crosses the legs for every responder that joins after the
// first attempt's window: it takes the open leg of the failed attempt.
func TestReconnectLegs_OldProtocolCrossesForEveryLateResponder(t *testing.T) {
	for _, oneWay := range []int{1, 2, 3} {
		p := rcParamsFor(oneWay, false)
		first := rcSchedule(p, p.window)[0]
		crossed, total := 0, 0
		for join := 0; join <= 1800; join++ {
			o := rcRun(p, join)
			total++
			if o.crossed {
				crossed++
			}
			if join >= first.end && !o.crossed {
				t.Fatalf("oneWay=%d join=%d: a late responder paired soundly under the old protocol", oneWay, join)
			}
		}
		t.Logf("old protocol, one way %d00 ms: %d of %d join times cross the legs", oneWay, crossed, total)
		if crossed == 0 {
			t.Fatalf("oneWay=%d: the model never crossed; it does not reproduce the bug", oneWay)
		}
	}
}

// The new protocol crosses only when the responder takes a live leg within
// one round trip of its attempt's end: the dial-back arrives after the window
// closed. That straddle is the residual, two one-way delays wide per attempt,
// and the leg the responder reads is then closed, so the backstop recovers it.
func TestReconnectLegs_NewProtocolCrossesOnlyInTheStraddle(t *testing.T) {
	for _, oneWay := range []int{1, 2, 3} {
		p := rcParamsFor(oneWay, true)
		crossed, total := 0, 0
		for join := 0; join <= 1800; join++ {
			o := rcRun(p, join)
			total++
			if !o.crossed {
				continue
			}
			crossed++
			a := rcSchedule(p, join+4*p.window)[o.k]
			if o.take < a.end-oneWay || o.take >= a.end+oneWay {
				t.Fatalf("oneWay=%d join=%d: crossed outside the straddle (take %d, window end %d)", oneWay, join, o.take, a.end)
			}
			// The responder reads a leg of an attempt that failed, and a failed
			// attempt closes its leg: the backstop sees the close and reconnects.
			if o.k >= o.j {
				t.Fatalf("oneWay=%d join=%d: crossed on a leg nothing closes (k=%d, j=%d)", oneWay, join, o.k, o.j)
			}
		}
		t.Logf("new protocol, one way %d00 ms: %d of %d join times cross the legs, all in the straddle, all on a closed leg", oneWay, crossed, total)
	}
}
