// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

// ABOUTME: Every guard of the governor against a fake clock, a fake process
// ABOUTME: clock, a fake power reader and fake link rates.

package codec

import (
	"fmt"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/stretchr/testify/require"
)

// fakeClock advances by step on every read, so an Encode (two reads) is
// charged step of codec time and costs two steps of wall time, and a sample
// read costs one step. advance moves it by hand.
type fakeClock struct {
	t    time.Time
	step time.Duration
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Unix(1_700_000_000, 0)} }

func (c *fakeClock) now() time.Time {
	t := c.t
	c.t = c.t.Add(c.step)
	return t
}

func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

// noCPU is a host without a process clock (the backstop is off).
func noCPU() (time.Duration, bool) { return 0, false }

func mains() Power   { return PowerMains }
func battery() Power { return PowerBattery }

func testGovernor(c *fakeClock, cpus int, budget float64, cpu func() (time.Duration, bool), power func() Power) *Governor {
	if cpu == nil {
		cpu = noCPU
	}
	if power == nil {
		power = mains
	}
	return newGovernor(governorConfig{cpus: cpus, budget: budget, now: c.now, cpu: cpu, power: power, inlinePower: true})
}

var (
	zstdPeer    = Policy{Peer: Set(0).With(Zstd1)}
	allPeer     = Policy{Peer: Set(0).With(Zstd1).With(Deflate).With(Zero)}
	phonePeer   = Policy{Peer: Set(0).With(Zstd1), Phone: true}
	aliceLog    = "alice-session.log"
	frameOfText = func(t *testing.T) []byte { return samples(t)["text"][:MaxFrame] }
)

// encodeOne packs one text frame of Bob's and reports the codec it got.
func encodeOne(t *testing.T, g *Governor, p Policy, m *Memo, kind Kind) ID {
	t.Helper()
	dst := make([]byte, 0, Bound)
	f, err := g.Encode(dst, frameOfText(t), p, m, kind)
	require.NoError(t, err)
	return f.Codec
}

func TestGovernor_RawPathCostsNothing(t *testing.T) {
	c := newFakeClock()
	c.step = time.Millisecond
	g := testGovernor(c, 4, 0, nil, nil)
	src := frameOfText(t)
	f, err := g.Encode(make([]byte, 0, Bound), src, Policy{}, NewMemo(aliceLog, src), KindBlock)
	require.NoError(t, err)
	require.Equal(t, Raw, f.Codec)
	require.Equal(t, time.Unix(1_700_000_000, 0), c.t, "the zero policy reads no clock")
	require.Equal(t, Stats{Budget: 1, Power: "mains"}, g.Stats(), "and counts nothing")
	f, err = g.Encode(nil, nil, zstdPeer, nil, KindBlock)
	require.NoError(t, err)
	require.Equal(t, Raw, f.Codec)
	require.Equal(t, time.Unix(1_700_000_000, 0), c.t, "an empty frame reads no clock")
}

func TestGovernor_ZeroRunIgnoresTheGuards(t *testing.T) {
	c := newFakeClock()
	g := testGovernor(c, 4, 0, nil, nil)
	g.over.Store(true) // the backstop tripped
	zeros := make([]byte, MaxFrame)
	f, err := g.Encode(make([]byte, 0, Bound), zeros, allPeer, NewMemo(aliceLog, zeros), KindProbe)
	require.NoError(t, err)
	require.Equal(t, Zero, f.Codec, "a zero run is length only and free, so no guard holds it")
	require.Equal(t, uint64(1), g.Stats().FramesZero)
	require.Equal(t, Raw, encodeOne(t, g, allPeer, NewMemo(aliceLog, nil), KindBlock), "the same guard holds a text frame")
	require.Equal(t, uint64(1), g.Stats().FramesGuard)
}

// The CPU guard: with the clock stepping 100 ms per read, an Encode is charged
// 100 ms of codec time in 300 ms of wall time, a third. A budget of 0.3 is then
// over after the first window and under after a raw one.
func TestGovernor_CPUGuard_OverBudgetSendsRawUntilTheNextWindowIsUnder(t *testing.T) {
	c := newFakeClock()
	c.step = 100 * time.Millisecond
	g := testGovernor(c, 4, 0.3, nil, nil)
	m := NewMemo(aliceLog, nil)
	var seq []ID
	for i := 0; i < 40; i++ {
		seq = append(seq, encodeOne(t, g, zstdPeer, m, KindBlock))
	}
	st := g.Stats()
	require.Equal(t, Zstd1, seq[0], "the first window packs: nothing is known yet")
	require.Greater(t, st.FramesGuard, uint64(0), "the window over budget sends raw")
	require.Greater(t, st.FramesPacked, uint64(1), "and packing resumes after a raw window")
	// Raw and packed windows alternate: a raw window costs no codec time, so
	// the next sample is under budget again.
	changes := 0
	for i := 1; i < len(seq); i++ {
		if seq[i] != seq[i-1] {
			changes++
		}
	}
	require.GreaterOrEqual(t, changes, 3, "packed, raw, packed, raw: %v", seq)
	require.InDelta(t, 1.0/3, st.CodecShare, 0.02, "the share is read from the codec's own count")
}

// The backstop: the process clock. A process at three cores on a four CPU
// host is above max(budget, cpus/2) = 2, whatever the codec's own count says.
func TestGovernor_Backstop_ProcessShareAboveHalfTheHostSendsRaw(t *testing.T) {
	c := newFakeClock()
	c.step = time.Millisecond
	start := c.t
	cpu := func() (time.Duration, bool) { return 3 * c.t.Sub(start), true }
	g := testGovernor(c, 4, 0, cpu, nil)
	require.Equal(t, 2.0, g.backstop)
	m := NewMemo(aliceLog, nil)
	require.Equal(t, Zstd1, encodeOne(t, g, zstdPeer, m, KindBlock), "the first window only seeds the clocks")
	c.advance(time.Second)
	require.Equal(t, Raw, encodeOne(t, g, zstdPeer, m, KindBlock), "the process is at three cores: raw")
	require.InDelta(t, 3, g.Stats().ProcShare, 0.05)
	require.Equal(t, uint64(1), g.Stats().FramesGuard)
	require.False(t, m.Raw(), "a guarded frame teaches the memo nothing: the file is not parked")
}

func TestGovernor_Battery_HalvesTheBudgetAndStaysRawAboveTheThreshold(t *testing.T) {
	c := newFakeClock()
	g := testGovernor(c, 8, 0, nil, battery)
	m := NewMemo(aliceLog, nil)
	require.Equal(t, PowerMains, g.powerNow(), "mains until the first read lands")
	require.Equal(t, Zstd1, encodeOne(t, g, zstdPeer, m, KindBlock))
	require.Equal(t, PowerBattery, g.powerNow(), "the first sample read the power state")
	require.Equal(t, BudgetBattery, g.budgetFor(zstdPeer), "half a core on battery")
	require.Equal(t, BudgetPhone, g.budgetFor(phonePeer), "a quarter for a phone, on any power")

	g.ObserveLink(60_000_000)
	require.Equal(t, Raw, encodeOne(t, g, zstdPeer, m, KindBlock), "on battery above 50 MB/s the link gets raw frames")
	require.Equal(t, "battery", g.Stats().Power)

	slow := testGovernor(newFakeClock(), 8, 0, nil, battery)
	encodeOne(t, slow, zstdPeer, m, KindBlock)
	slow.ObserveLink(40_000_000)
	require.Equal(t, Zstd1, encodeOne(t, slow, zstdPeer, m, KindBlock), "below it the codec runs")
}

func TestGovernor_PowerIsReadOncePerInterval(t *testing.T) {
	c := newFakeClock()
	reads := 0
	g := testGovernor(c, 8, 0, nil, func() Power { reads++; return PowerMains })
	m := NewMemo(aliceLog, nil)
	for i := 0; i < 5; i++ {
		encodeOne(t, g, zstdPeer, m, KindBlock)
		c.advance(2 * time.Second)
	}
	require.Equal(t, 1, reads, "ten seconds in: one read")
	c.advance(powerEvery)
	encodeOne(t, g, zstdPeer, m, KindBlock)
	require.Equal(t, 2, reads, "the next read after powerEvery")
}

// The rate guard: an executable packs at 223 MB/s to 49%, a log at 738 MB/s to
// 6.1%. At 1 GbE one core keeps both on; half or a quarter core turns the
// executable off and keeps the log.
func TestGovernor_RateGuard_BudgetTimesEncodeRateAgainstTheLink(t *testing.T) {
	exe := NewMemo("kd", nil)
	exe.rate.add(223e6)
	exe.ratio.add(0.489)
	log := NewMemo(aliceLog, nil)
	log.rate.add(738e6)
	log.ratio.add(0.061)

	type powerCase struct {
		name  string
		power func() Power
		p     Policy
		link  uint64
		m     *Memo
		want  ID
	}
	cases := []powerCase{
		{"executable, one core, 1 GbE", mains, zstdPeer, 117e6, exe, Zstd1},
		{"executable, battery, 1 GbE", battery, zstdPeer, 117e6, exe, Raw},
		{"executable, phone, 1 GbE", mains, phonePeer, 117e6, exe, Raw},
		{"executable, one core, 2.5 Gbit", mains, zstdPeer, 300e6, exe, Raw},
		{"executable, phone, bridge", mains, phonePeer, 31e6, exe, Zstd1},
		{"log, one core, 1 GbE", mains, zstdPeer, 117e6, log, Zstd1},
		{"log, phone, 1 GbE", mains, phonePeer, 117e6, log, Zstd1},
		{"log, one core, 10 GbE", mains, zstdPeer, 1200e6, log, Raw},
		{"link unknown packs and learns", mains, zstdPeer, 0, exe, Zstd1},
	}
	testkit.RunTable(t, cases, func(tc powerCase) string { return tc.name },
		func(t *testing.T, tc powerCase) error {
			c := newFakeClock()
			g := testGovernor(c, 8, 0, nil, tc.power)
			encodeOne(t, g, tc.p, NewMemo("seed", nil), KindBlock) // the first sample reads the power
			if tc.link > 0 {
				g.ObserveLink(tc.link)
			}
			require.Equal(t, tc.want, encodeOne(t, g, tc.p, tc.m, KindBlock))
			return nil
		})
}

// The latency guard: a 2 MiB probe packs when encode, packed transfer and
// decode beat the raw transfer. An executable's probe stays raw at 1 GbE and
// packs at the bridge rate; a log's packs at both.
func TestGovernor_LatencyGuard_ProbesPackOnlyWhenTheyArriveEarlier(t *testing.T) {
	exe := NewMemo("kd", nil)
	exe.rate.add(223e6)
	exe.ratio.add(0.489)
	log := NewMemo(aliceLog, nil)
	log.rate.add(738e6)
	log.ratio.add(0.061)
	type guardCase struct {
		name string
		link uint64
		m    *Memo
		kind Kind
		want ID
	}
	cases := []guardCase{
		{"executable probe, 1 GbE", 117e6, exe, KindProbe, Raw},
		{"executable block, 1 GbE", 117e6, exe, KindBlock, Zstd1},
		{"executable probe, bridge", 31e6, exe, KindProbe, Zstd1},
		{"executable probe, direct WAN", 59e6, exe, KindProbe, Zstd1},
		{"log probe, 1 GbE", 117e6, log, KindProbe, Zstd1},
		{"log probe, 5 Gbit", 600e6, log, KindProbe, Raw},
		{"probe on an unknown link", 0, exe, KindProbe, Zstd1},
	}
	testkit.RunTable(t, cases, func(tc guardCase) string { return tc.name },
		func(t *testing.T, tc guardCase) error {
			c := newFakeClock()
			g := testGovernor(c, 8, 0, nil, nil)
			if tc.link > 0 {
				g.ObserveLink(tc.link)
			}
			require.Equal(t, tc.want, encodeOne(t, g, zstdPeer, tc.m, tc.kind))
			return nil
		})
}

// Before a file taught anything, its probes read what every file so far
// taught (the process prior) and its first other frame is its trial; before
// the prior knows anything, they pack and learn.
func TestGovernor_PriorStandsInForAnUnknownFile(t *testing.T) {
	c := newFakeClock()
	g := testGovernor(c, 8, 0, nil, nil)
	g.ObserveLink(300e6)
	require.Equal(t, Zstd1, encodeOne(t, g, zstdPeer, NewMemo("first", nil), KindProbe), "nothing known: pack")
	g.priorRate.add(223e6)
	g.priorRatio.add(0.489)
	second := NewMemo("second", nil)
	require.Equal(t, Raw, encodeOne(t, g, zstdPeer, second, KindProbe), "the prior says the link outruns the encoder")
	require.Equal(t, Zstd1, encodeOne(t, g, zstdPeer, second, KindBlock), "the file's first block is its trial")
	fast := NewMemo("third", nil)
	fast.rate.add(738e6)
	fast.ratio.add(0.061)
	require.Equal(t, Zstd1, encodeOne(t, g, zstdPeer, fast, KindBlock), "a file's own numbers win over the prior")
}

func TestGovernor_MemoLearnsRateAndRatio(t *testing.T) {
	c := newFakeClock()
	c.step = time.Millisecond
	g := testGovernor(c, 8, 0, nil, nil)
	text := NewMemo(aliceLog, nil)
	require.Equal(t, Zstd1, encodeOne(t, g, zstdPeer, text, KindBlock))
	rate, ratio, known := text.Rate()
	require.True(t, known)
	require.InDelta(t, float64(MaxFrame)/0.001, rate, 1, "one frame in one millisecond of codec time")
	require.Less(t, ratio, 0.5, "text packs well")

	random := NewMemo("noise.bin", nil)
	src := samples(t)["random"][:MaxFrame]
	f, err := g.Encode(make([]byte, 0, Bound), src, zstdPeer, random, KindBlock)
	require.NoError(t, err)
	require.Equal(t, Raw, f.Codec)
	_, ratio, known = random.Rate()
	require.True(t, known, "an attempt that stayed raw still teaches")
	require.Equal(t, 1.0, ratio)

	parked := NewMemo("clip.mp4", []byte{0, 0, 0, 0x18, 'f', 't', 'y', 'p'})
	f, err = g.Encode(make([]byte, 0, Bound), src, zstdPeer, parked, KindBlock)
	require.NoError(t, err)
	require.Equal(t, Raw, f.Codec)
	_, _, known = parked.Rate()
	require.False(t, known, "a sniffed file never attempts")
	st := g.Stats()
	require.Equal(t, uint64(1), st.FramesPacked)
	require.Equal(t, uint64(2), st.FramesRaw)
	require.Equal(t, uint64(3*MaxFrame), st.EncodeBytes)
	require.Less(t, st.WireBytes, st.EncodeBytes)
	require.Greater(t, st.EncodeRate, 0.0)
}

// A codec-bound sender explores: after exploreEvery bound windows two raw
// windows follow, and none while that raw rate is under a minute old. The fed 2
// MB/s link is one the budgeted encoder beats.
func TestGovernor_ExploresTheRawLinkWhenCodecBound(t *testing.T) {
	c := newFakeClock()
	c.step = 100 * time.Millisecond
	g := testGovernor(c, 8, 0.45, nil, nil)
	g.noteStream(time.Millisecond, 9*time.Millisecond) // the streams are inside the codec
	m := NewMemo(aliceLog, nil)
	var seq []ID
	for i := 0; i < 110; i++ { // a packed frame costs four reads here: about forty seconds of fake time
		g.ObserveLink(2_000_000) // the sampler is alive
		seq = append(seq, encodeOne(t, g, zstdPeer, m, KindBlock))
	}
	st := g.Stats()
	require.LessOrEqual(t, st.CodecShare, 0.45, "never over budget")
	first := -1
	for i, id := range seq {
		if id == Raw {
			first = i
			break
		}
	}
	require.GreaterOrEqual(t, first, exploreEvery*2, "exploreEvery bound windows of packed frames first, then the exploration: %v", seq[:40])
	require.GreaterOrEqual(t, st.FramesGuard, uint64(8), "two raw windows of about five frames each (a raw frame costs two clock reads here)")
	require.Less(t, st.FramesGuard, uint64(40), "and no more within the minute")
	require.NotEqual(t, int64(0), g.rawLinkAt.Load(), "a tick during the raw windows is a raw measurement")
	tail := seq[len(seq)-60:]
	for i, id := range tail {
		require.Equal(t, Zstd1, id, "no second exploration within a minute of a raw measurement (tail index %d): %v", i, tail)
	}
}

// A sender whose streams sit in Send (a saturated link) is not codec-bound,
// whatever its codec share says, and a process nobody feeds link rates to
// has no reader for a raw measurement: neither explores.
func TestGovernor_SaturatedOrUnobservedLinkIsNotExplored(t *testing.T) {
	c := newFakeClock()
	c.step = 100 * time.Millisecond
	saturated := testGovernor(c, 8, 0.45, nil, nil)
	saturated.noteStream(9*time.Millisecond, time.Millisecond) // the streams wait in Send
	unobserved := testGovernor(c, 8, 0.45, nil, nil)
	unobserved.noteStream(time.Millisecond, 9*time.Millisecond)
	m := NewMemo(aliceLog, nil)
	for i := 0; i < 200; i++ {
		saturated.ObserveLink(2_000_000)
		require.Equal(t, Zstd1, encodeOne(t, saturated, zstdPeer, m, KindBlock), "saturated, frame %d", i)
		require.Equal(t, Zstd1, encodeOne(t, unobserved, zstdPeer, m, KindBlock), "unobserved, frame %d", i)
	}
	require.Equal(t, uint64(0), saturated.Stats().FramesGuard)
	require.Equal(t, uint64(0), unobserved.Stats().FramesGuard)
}

func TestGovernor_HostBudgets(t *testing.T) {
	c := newFakeClock()
	type hostCase struct {
		cpus         int
		budget       float64
		host, backst float64
	}
	cases := []hostCase{
		{12, 0, 1, 6},    // 12 CPUs: one core, the backstop at half the host
		{4, 0, 1, 2},     // a four-CPU host
		{2, 0, 1, 1},     // a two-CPU host: one core is half of it
		{1, 0, 0.5, 0.5}, // one CPU: half a core
		{4, 2, 2, 2},     // KD_COMPRESSION_BUDGET=2 on a NAS
		{12, 0.5, 0.5, 6},
	}
	testkit.RunTable(t, cases, func(tc hostCase) string { return fmt.Sprintf("cpus %d budget %v", tc.cpus, tc.budget) },
		func(t *testing.T, tc hostCase) error {
			g := testGovernor(c, tc.cpus, tc.budget, nil, nil)
			require.Equal(t, tc.host, g.HostBudget(), "cpus %d budget %v", tc.cpus, tc.budget)
			require.Equal(t, tc.backst, g.backstop, "cpus %d budget %v", tc.cpus, tc.budget)
			return nil
		})
}

func TestGovernor_DecodeIsTimedAndCounted(t *testing.T) {
	c := newFakeClock()
	c.step = time.Millisecond
	g := testGovernor(c, 8, 0, nil, nil)
	src := frameOfText(t)
	f, err := g.Encode(make([]byte, 0, Bound), src, zstdPeer, NewMemo(aliceLog, src), KindBlock)
	require.NoError(t, err)
	out, err := g.Decode(make([]byte, 0, MaxFrame), f)
	require.NoError(t, err)
	require.Equal(t, src, out)
	raw, err := g.Decode(nil, Frame{Codec: Raw, RawSize: uint32(len(src)), Data: src})
	require.NoError(t, err)
	require.Equal(t, src, raw)
	st := g.Stats()
	require.Equal(t, uint64(1), st.DecodeFrames, "a raw frame is not a decode")
	require.Equal(t, uint64(MaxFrame), st.DecodeBytes)
	require.Equal(t, int64(time.Millisecond), st.DecodeNanos)
	require.Equal(t, int64(time.Millisecond), st.EncodeNanos)
}

func TestGovernor_LinkRateIsAnAverageThatAZeroResets(t *testing.T) {
	c := newFakeClock()
	g := testGovernor(c, 8, 0, nil, nil)
	g.ObserveLink(100e6)
	g.ObserveLink(200e6)
	link, known := g.link.get()
	require.True(t, known)
	require.InDelta(t, 125e6, link, 1, "one quarter of the way to the new sample")
	g.ObserveLink(0)
	_, known = g.link.get()
	require.False(t, known, "an idle second says nothing about the link")
}

// The sampler reports traffic, not capacity: a 16 MiB block that crossed
// loopback at 1.2 GB/s says the link is at least that, whatever the quiet
// seconds after it report. The peak holds for a minute, then halves.
func TestGovernor_LinkPeakHoldsThroughQuietSecondsAndDecays(t *testing.T) {
	c := newFakeClock()
	g := testGovernor(c, 8, 0, nil, nil)
	g.ObserveLink(1200e6)
	g.ObserveLink(0)
	g.ObserveLink(2e6) // one probe in a quiet second
	link, known := g.linkRate()
	require.True(t, known)
	require.Equal(t, 1200e6, link, "the peak is the link")
	require.Equal(t, uint64(1200e6), g.Stats().LinkBps)
	log := NewMemo(aliceLog, nil)
	log.rate.add(738e6)
	log.ratio.add(0.061)
	require.Equal(t, Raw, encodeOne(t, g, zstdPeer, log, KindProbe), "a probe on loopback stays raw")
	require.Equal(t, Raw, encodeOne(t, g, zstdPeer, log, KindBlock), "and so does a block: the link outruns the encoder")

	c.advance(peakHalfLife)
	g.ObserveLink(2e6)
	link, _ = g.linkRate()
	require.Equal(t, 600e6, link, "a minute without a higher rate halves the peak")
	c.advance(peakHalfLife)
	g.ObserveLink(2e6)
	c.advance(peakHalfLife)
	g.ObserveLink(2e6)
	c.advance(peakHalfLife)
	g.ObserveLink(2e6)
	link, _ = g.linkRate()
	require.Equal(t, 75e6, link)
	require.Equal(t, Zstd1, encodeOne(t, g, zstdPeer, log, KindBlock), "the log packs again once the link reads as a WAN")
}
