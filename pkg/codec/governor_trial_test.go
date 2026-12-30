// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: The trial: a file with no numbers of its own gets one attempt off
// ABOUTME: the probe path, so one incompressible file cannot stop packing.

package codec

import (
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/stretchr/testify/require"
)

// bridgeRate is a link through the bridge between two continents, in bytes
// per second.
const bridgeRate = 23_000_000

// trialRig is a governor on a known link whose fake clock charges each
// attempt one millisecond, with a power reader the test sets.
type trialRig struct {
	c     *fakeClock
	g     *Governor
	power Power
}

func newTrialRig(link uint64) *trialRig {
	r := &trialRig{c: newFakeClock(), power: PowerMains}
	r.c.step = time.Millisecond
	r.g = testGovernor(r.c, 8, 0, nil, func() Power { return r.power })
	r.g.ObserveLink(link)
	return r
}

// encodeFrame packs one frame and returns the codec it got.
func encodeFrame(t *testing.T, g *Governor, m *Memo, src []byte, kind Kind) ID {
	t.Helper()
	f, err := g.Encode(make([]byte, 0, Bound), src, zstdPeer, m, kind)
	require.NoError(t, err)
	return f.Codec
}

// attempts counts the frames the codec tried: packed, or raw after the try.
// A parked frame counts as raw too, so the files it measures are not
// sniffed and stay under RawRunLimit raw attempts.
func attempts(g *Governor) uint64 {
	st := g.Stats()
	return st.FramesPacked + st.FramesRaw
}

// spoil is one incompressible probe on a fresh governor: nothing is known, so
// it is tried, and its raw outcome sets the process prior's ratio to 1.
func spoil(t *testing.T, g *Governor, random []byte) {
	t.Helper()
	require.Equal(t, Raw, encodeFrame(t, g, NewMemo("seek-b1.bin", random[:64]), random, KindProbe))
	ratio, known := g.priorRatio.get()
	require.True(t, known)
	require.Equal(t, 1.0, ratio, "one incompressible attempt sets the prior ratio to 1")
}

// One random file, then a log: the log's first block is its trial, and from
// then on the log's own numbers decide, not the prior the random file set.
func TestGovernor_CompressibleFilePacksAfterAnIncompressibleOne(t *testing.T) {
	r := newTrialRig(bridgeRate)
	s := samples(t)
	spoil(t, r.g, s["random"][:MaxFrame])
	text := s["text"][:MaxFrame]
	log := NewMemo("log96.log", text[:64])
	got := make([]ID, 0, 192)
	for range 192 {
		got = append(got, encodeFrame(t, r.g, log, text, KindBlock))
		r.c.advance(10 * time.Millisecond)
	}
	packed := 0
	for _, id := range got {
		if id == Zstd1 {
			packed++
		}
	}
	t.Logf("the log after one random file: %d of 192 frames packed, guard-raw %d", packed, r.g.Stats().FramesGuard)
	for i := 1; i < len(got); i++ {
		require.Equal(t, Zstd1, got[i], "frame %d of the log: %d of 192 packed", i, packed)
	}
}

// A file that does not compress costs one attempt: the trial teaches it a
// ratio of 1 and its own numbers hold the rest raw. A clock too coarse to
// time the attempt teaches nothing, and the trial must not repeat then.
func TestGovernor_IncompressibleFileCostsOneAttempt(t *testing.T) {
	type clockCase struct {
		name string
		step time.Duration
	}
	cases := []clockCase{
		{"the clock times the attempt", time.Millisecond},
		{"the clock is too coarse to time it", 0},
	}
	testkit.RunTable(t, cases, func(tc clockCase) string { return tc.name },
		func(t *testing.T, tc clockCase) error {
			c := newFakeClock()
			c.step = tc.step
			g := testGovernor(c, 8, 0, nil, nil)
			g.ObserveLink(bridgeRate)
			g.priorRate.add(375e6) // what one incompressible attempt teaches
			g.priorRatio.add(1)
			random := samples(t)["random"][:MaxFrame]
			m := NewMemo("backup.gpg", random[:64])
			before := attempts(g)
			for i := range RawRunLimit - 1 {
				require.Equal(t, Raw, encodeFrame(t, g, m, random, KindBlock), "frame %d", i)
				c.advance(10 * time.Millisecond)
			}
			require.Equal(t, uint64(1), attempts(g)-before, "one attempt for a file that stays raw")
			require.Equal(t, uint64(RawRunLimit-2), g.Stats().FramesGuard, "its later frames are held raw")
			// A frame with no memo has no file to count a trial for.
			require.Equal(t, Raw, encodeFrame(t, g, nil, random, KindBlock))
			require.Equal(t, uint64(1), attempts(g)-before, "no trial without a memo")
			return nil
		})
}

// A probe of a file with no numbers follows the prior: a person waits on it,
// so it never pays for a trial. It does not spend the trial either: the
// file's first block takes it, and the file's numbers then decide its probes.
func TestGovernor_ProbeOfAnUnknownFileFollowsThePrior(t *testing.T) {
	r := newTrialRig(bridgeRate)
	s := samples(t)
	spoil(t, r.g, s["random"][:MaxFrame])
	text := s["text"][:MaxFrame]
	m := NewMemo("notes.txt", text[:64])
	before := attempts(r.g)
	for i := range 4 {
		require.Equal(t, Raw, encodeFrame(t, r.g, m, text, KindProbe), "probe %d", i)
		r.c.advance(10 * time.Millisecond)
	}
	require.Equal(t, before, attempts(r.g), "no attempt on the path a person waits on")
	require.Equal(t, Zstd1, encodeFrame(t, r.g, m, text, KindBlock), "the first block is the file's trial")
	require.Equal(t, before+1, attempts(r.g))
	require.Equal(t, Zstd1, encodeFrame(t, r.g, m, text, KindProbe), "the file's own numbers now decide its probes")
}

// The guards that do not read the prior hold a trial back too: the CPU
// guard, the battery rule and the sniff. A held frame does not spend the
// trial, so the file's next block takes it once the guard lets go.
func TestGovernor_TrialMeetsTheCPUBatteryAndSniffGuards(t *testing.T) {
	mp4 := append([]byte{0, 0, 0, 0x18, 'f', 't', 'y', 'p'}, make([]byte, 56)...)
	type guardCase struct {
		name    string
		link    uint64
		memos   func(text []byte) (held, next *Memo)
		hold    func(r *trialRig)
		release func(r *trialRig)
	}
	same := func(name string) func([]byte) (*Memo, *Memo) {
		return func(text []byte) (*Memo, *Memo) { m := NewMemo(name, text[:64]); return m, m }
	}
	cases := []guardCase{
		{
			name:    "over the CPU budget",
			link:    bridgeRate,
			memos:   same("build.log"),
			hold:    func(r *trialRig) { r.g.codecShare.Store(math.Float64bits(2 * r.g.HostBudget())) },
			release: func(r *trialRig) { r.c.advance(sampleEvery) }, // the next window closes under budget
		},
		{
			name:    "on battery above the raw limit",
			link:    BatteryRawAbove + 10_000_000,
			memos:   same("build.log"),
			hold:    func(r *trialRig) { r.power = PowerBattery; r.c.advance(powerEvery) },
			release: func(r *trialRig) { r.power = PowerMains; r.c.advance(powerEvery) },
		},
		{
			name: "a sniffed type",
			link: bridgeRate,
			memos: func(text []byte) (*Memo, *Memo) {
				return NewMemo("clip.mp4", mp4), NewMemo("build.log", text[:64])
			},
			hold:    func(*trialRig) {},
			release: func(*trialRig) {},
		},
	}
	testkit.RunTable(t, cases, func(tc guardCase) string { return tc.name },
		func(t *testing.T, tc guardCase) error {
			r := newTrialRig(tc.link)
			s := samples(t)
			spoil(t, r.g, s["random"][:MaxFrame])
			text := s["text"][:MaxFrame]
			held, next := tc.memos(text)
			// An attempt is charged one clock step of codec time; a held or
			// parked frame none (zstdPeer has no zero scan to charge).
			spent := r.g.Stats().EncodeNanos
			tc.hold(r)
			require.Equal(t, Raw, encodeFrame(t, r.g, held, text, KindBlock), "the guard holds the block")
			require.Equal(t, spent, r.g.Stats().EncodeNanos, "no attempt while the guard holds")
			tc.release(r)
			require.Equal(t, Zstd1, encodeFrame(t, r.g, next, text, KindBlock), "the trial once the guard lets go")
			require.Equal(t, spent+int64(r.c.step), r.g.Stats().EncodeNanos, "one attempt")
			return nil
		})
}

// trialFile is one file of a property case: its content, a key of samples
// or "half" (half text, half random), and the kind of each of its frames.
type trialFile struct {
	content string
	kinds   []Kind
}

func (f trialFile) frame(s map[string][]byte) []byte {
	if f.content == "half" {
		return s["mixed"][MaxFrame/2 : MaxFrame/2+MaxFrame]
	}
	return s[f.content][:MaxFrame]
}

// drawTrialCase draws a link and a list of files. Case 0 is the shape that
// stopped the governor: one random probe, then a log read by probes first.
func drawTrialCase(rng *rand.Rand, i int) (uint64, []trialFile) {
	if i == 0 {
		return bridgeRate, []trialFile{
			{content: "random", kinds: []Kind{KindProbe}},
			{content: "text", kinds: []Kind{KindProbe, KindProbe, KindBlock, KindBlock, KindStream, KindBatch}},
		}
	}
	links := []uint64{8_000_000, bridgeRate, 59_000_000, 117_000_000}
	files := make([]trialFile, 2+rng.IntN(7))
	for j := range files {
		files[j].content = []string{"text", "json", "half", "random"}[rng.IntN(4)]
		files[j].kinds = make([]Kind, 1+rng.IntN(6))
		for k := range files[j].kinds {
			files[j].kinds[k] = []Kind{KindProbe, KindBlock, KindStream, KindBatch}[rng.IntN(4)]
		}
	}
	return links[rng.IntN(len(links))], files
}

// envCount reads a non-negative integer from the environment, or def.
func envCount(name string, def uint64) uint64 {
	if v, err := strconv.ParseUint(os.Getenv(name), 10, 64); err == nil {
		return v
	}
	return def
}

// Property: files in any order, compressible or not, probes mixed in. Every
// compressible file packs from its second non-probe frame at the latest, and
// no file gets more than one trial. KD_TRIAL_SEED replays a logged seed.
func TestGovernor_EveryFileGetsOneTrialInAnyOrder(t *testing.T) {
	seed := envCount("KD_TRIAL_SEED", uint64(time.Now().UnixNano()))
	cases := int(envCount("KD_TRIAL_CASES", 48))
	t.Logf("KD_TRIAL_SEED=%d KD_TRIAL_CASES=%d", seed, cases)
	rng := rand.New(rand.NewPCG(seed, 0))
	s := samples(t)
	for i := range cases {
		link, files := drawTrialCase(rng, i)
		t.Run(fmt.Sprintf("case%02d", i), func(t *testing.T) { checkTrials(t, s, link, files) })
	}
}

func checkTrials(t *testing.T, s map[string][]byte, link uint64, files []trialFile) {
	r := newTrialRig(link)
	for j, f := range files {
		src := f.frame(s)
		m := NewMemo(fmt.Sprintf("f%02d.%s", j, f.content), src[:64])
		tried, blank := 0, 0 // attempts; attempts while the file had no numbers
		var nonProbe []ID
		for _, kind := range f.kinds {
			_, _, known := m.Rate()
			before := attempts(r.g)
			id := encodeFrame(t, r.g, m, src, kind)
			if attempts(r.g) > before {
				tried++
				if !known {
					blank++
				}
			}
			if kind != KindProbe {
				nonProbe = append(nonProbe, id)
			}
			r.c.advance(10 * time.Millisecond)
		}
		what := fmt.Sprintf("link %d, file %d of %d (%s, kinds %v)", link, j, len(files), f.content, f.kinds)
		require.LessOrEqual(t, blank, 1, "%s: one trial at most", what)
		if f.content == "random" {
			require.LessOrEqual(t, tried, 1, "%s: a file that stays raw costs one attempt at most", what)
			continue
		}
		for k := 1; k < len(nonProbe); k++ {
			require.Equal(t, Zstd1, nonProbe[k], "%s: non-probe frame %d", what, k)
		}
	}
}
