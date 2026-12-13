// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: The clock the codec times its attempts with: fine enough on every
// ABOUTME: system, and a coarse one still lets a compressible file pack.

package codec

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// smallestStep reads the clock until it has moved want times or n reads have
// passed, and returns the smallest positive difference between two reads in a
// row and how many were positive.
func smallestStep(now func() time.Time, n, want int) (time.Duration, int) {
	var step time.Duration
	seen := 0
	prev := now()
	for i := 0; i < n && seen < want; i++ {
		t := now()
		if d := t.Sub(prev); d > 0 {
			if seen == 0 || d < step {
				step = d
			}
			seen++
		}
		prev = t
	}
	return step, seen
}

// The governor's own clock times every attempt. Its step must be far below one
// attempt (about a millisecond for 512 KiB), or attempts read as zero time and
// teach nothing, as they do with Go's clock on Windows.
func TestGovernor_DefaultClockTimesEveryAttempt(t *testing.T) {
	g := newGovernor(governorConfig{cpus: 8, cpu: noCPU, power: mains, inlinePower: true})
	step, seen := smallestStep(g.now, 1<<21, 200)
	t.Logf("the codec clock: smallest positive step %v over %d positive steps", step, seen)
	require.Positive(t, seen, "the clock never moved")
	require.LessOrEqual(t, step, 100*time.Microsecond, "the step must be far below one attempt")
	text := samples(t)["text"][:MaxFrame]
	zero := 0
	for i := range 50 {
		before := g.Stats().EncodeNanos
		require.Equal(t, Zstd1, encodeFrame(t, g, NewMemo(fmt.Sprintf("f%02d.log", i), text[:64]), text, KindBlock))
		if g.Stats().EncodeNanos == before {
			zero++
		}
	}
	require.Zero(t, zero, "attempts timed as zero, of 50")
}

// steppedClock reads in whole steps, as Go's clock does on Windows: a read
// returns the true time rounded down to a step, then the true time moves on by
// per. An attempt (two reads) times as zero or as a whole step.
type steppedClock struct {
	t    time.Time
	per  time.Duration
	step time.Duration
}

func (c *steppedClock) now() time.Time {
	r := c.t.Truncate(c.step)
	c.t = c.t.Add(c.per)
	return r
}

// to moves the true time on to the next instant at phase p of a step.
func (c *steppedClock) to(p time.Duration) {
	d := p - c.t.Sub(c.t.Truncate(c.step))
	if d < 0 {
		d += c.step
	}
	c.t = c.t.Add(d)
}

// On a clock that reads in 10 ms steps a compressible file after an
// incompressible one still packs: its trial, timed as zero, teaches the file
// its ratio, and the prior lends the encode rate the clock could not read.
func TestGovernor_CoarseClockStillPacksACompressibleFile(t *testing.T) {
	c := &steppedClock{t: time.Unix(1_700_000_000, 0), per: time.Millisecond, step: 10 * time.Millisecond}
	g := newGovernor(governorConfig{cpus: 8, now: c.now, cpu: noCPU, power: mains, inlinePower: true})
	g.ObserveLink(bridgeRate)
	s := samples(t)
	random := s["random"][:MaxFrame]
	c.to(8 * time.Millisecond) // the random attempt's two reads straddle a step: it times as 10 ms
	require.Equal(t, Raw, encodeFrame(t, g, NewMemo("seek-b1.bin", random[:64]), random, KindProbe))
	rate, timed := g.priorRate.get()
	ratio, _ := g.priorRatio.get()
	require.True(t, timed, "the random attempt was timed")
	t.Logf("the prior after one random attempt: %.1f MB/s, ratio %.3f", rate/1e6, ratio)
	text := s["text"][:MaxFrame]
	log := NewMemo("log96.log", text[:64])
	c.to(0) // the log's trial reads inside one step: it times as zero
	got := make([]ID, 0, 192)
	for range 192 {
		got = append(got, encodeFrame(t, g, log, text, KindBlock))
		c.t = c.t.Add(23 * time.Millisecond) // a raw 512 KiB frame on the link
	}
	packed := 0
	for _, id := range got {
		if id == Zstd1 {
			packed++
		}
	}
	t.Logf("the log on a 10 ms clock: %d of 192 frames packed, guard-raw %d", packed, g.Stats().FramesGuard)
	for i := 1; i < len(got); i++ {
		require.Equal(t, Zstd1, got[i], "frame %d of the log: %d of 192 packed", i, packed)
	}
}
