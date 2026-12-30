// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package codec

import (
	"testing"
	"time"
)

// A slow encoder, as under the race detector, pushes the codec's share of the
// last window over the budget, and the CPU guard then sends frames raw. This is
// right for a session; it is why a test fixture must not pack on Default, whose
// share is what the tests before it left (experiments/2026-12-06-codec-race-order).
func TestGovernor_ASlowEncoderTripsTheCPUGuard(t *testing.T) {
	c := newFakeClock()
	c.step = 100 * time.Millisecond // each clock read costs 100 ms: an encode measures one step
	g := testGovernor(c, 8, 0.2, nil, nil)
	frame := frameOfText(t)
	m := NewMemo(aliceLog, frame[:64])
	for range 40 {
		if _, err := g.Encode(nil, frame, zstdPeer, m, KindStream); err != nil {
			t.Fatal(err)
		}
	}
	st := g.Stats()
	if st.FramesPacked == 0 {
		t.Fatalf("no frame packed before the first window closed: %+v", st)
	}
	if st.FramesGuard == 0 {
		t.Fatalf("a codec share of about a third against a budget of 0.2 held no frame: %+v", st)
	}
}

// The pinned governor packs every frame worth packing: its clock stands still,
// so no window ever closes and no guard ever holds.
func TestPinnedGovernor_PacksWhateverTheHostDoes(t *testing.T) {
	g := NewPinnedGovernor()
	frame := frameOfText(t)
	m := NewMemo(aliceLog, frame[:64])
	const n = 200
	for range n {
		f, err := g.Encode(nil, frame, zstdPeer, m, KindStream)
		if err != nil {
			t.Fatal(err)
		}
		if f.Codec == Raw {
			t.Fatalf("a text frame went raw: %+v", g.Stats())
		}
	}
	if st := g.Stats(); st.FramesPacked != n || st.FramesGuard != 0 {
		t.Fatalf("packed %d of %d, %d held by a guard; want all packed", st.FramesPacked, n, st.FramesGuard)
	}
}
