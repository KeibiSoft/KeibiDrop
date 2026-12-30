// ABOUTME: UX-latency regression guards: forcing the in-band ratchet (and the reconnect
// ABOUTME: fold path) must not add user-perceptible lag to reconnect, first-byte, burst, or edit.

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

package tests

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	"github.com/stretchr/testify/require"
)

// These tests prove the zero-downtime rekey adds no user-perceptible lag. Each measures a
// user-visible latency with the ratchet forced to rotate constantly versus an unforced
// baseline, and confirms the ratchet actually rotated (an epoch delta, else the test is
// vacuous). Both arms run in ONE session, in alternating blocks (uxlatPaired), so whatever
// the machine does to one arm it does to the other. The rekey lives at the session layer
// below both FUSE and non-FUSE, so both modes ratchet identically.
const (
	// uxlatSmallFileSize: a small file whose "first block" is the whole file (FUSE fetches it
	// in one shot).
	uxlatSmallFileSize = 64 << 10

	// uxlatForcedRekeyBytes forces the writer to ratchet about every half small-file, so a
	// handful of transfers crosses many key-epochs (bypassing the 1 MiB production floor).
	uxlatForcedRekeyBytes = 32 << 10

	// uxlatMinBumps is the floor of forced epoch advances a test must observe to prove the
	// ratchet actually rotated.
	uxlatMinBumps = 10
)

// uxlatPattern builds size bytes of deterministic seed-dependent content,
// incompressible so the forced ratchet sees the whole payload on the wire (a
// sparse-hole read, all zeros, is still told apart).
func uxlatPattern(seed, size int) []byte {
	return incompressibleBytes(uint64(seed), size) //nolint:gosec // G115: seed is a small non-negative counter
}

// uxlatRevision builds a same-size file body whose first 8 bytes encode rev, so a peer can
// tell which in-place revision it fetched (the hard same-size in-place-edit
// case); the rest is incompressible, as in uxlatPattern.
func uxlatRevision(rev, size int) []byte {
	b := incompressibleBytes(uint64(rev)+1<<32, size) //nolint:gosec // G115: rev is a small non-negative counter
	binary.BigEndian.PutUint64(b, uint64(rev))        //nolint:gosec // G115: rev is a small non-negative counter
	return b
}

// uxlatReadWhole opens path and reads exactly size bytes; a short read surfaces as an error,
// catching a truncated on-demand fetch.
func uxlatReadWhole(path string, size int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close() //nolint:errcheck // read-only handle
	buf := make([]byte, size)
	n, err := io.ReadFull(f, buf)
	if err != nil {
		return nil, err
	}
	return buf[:n], nil
}

// uxlatBlockPattern is the order of the blocks of a paired run: B baseline, F forced. Every
// four blocks hold two pairs of neighbours, (first, second) and (fourth, third), so a drift
// over the run falls on both arms alike.
const uxlatBlockPattern = "BFFB"

// uxlatBlock is one block of a paired run: operations done one after another under one
// ratchet setting, in the same session as every other block of the run.
type uxlatBlock struct {
	forced bool
	lat    []time.Duration
	bumps  int // writer-epoch advances while the block ran
}

// uxlatHoldThreshold puts the ratchet threshold back at the end of the test. Call it before the
// pair is set up, so the restore runs after the teardown, when no writer reads the value.
func uxlatHoldThreshold(t *testing.T) {
	t.Helper()
	testkit.Swap(t, session.RekeyBytesThreshold, session.RekeyBytesThreshold.Load())
}

// uxlatPaired runs blocks*per operations in ONE session, in blocks that alternate between the
// session's own ratchet threshold and the forced one. op does operation i and returns how long
// it took. Both arms share the pair, its lanes, the disk and the second of the run; between two
// neighbouring blocks only the ratchet differs. Two sessions run one after the other do not
// have that: on 2026-12-06 one CI machine served some sessions ten times slower than others,
// baseline sessions too, and a test that compared a slow forced session with a fast baseline
// session failed on it.
func uxlatPaired(getEpoch func() uint16, blocks, per int, op func(i int) time.Duration) []uxlatBlock {
	normal := session.RekeyBytesThreshold.Load()
	out := make([]uxlatBlock, blocks)
	for b := range out {
		blk := &out[b]
		blk.forced = uxlatBlockPattern[b%len(uxlatBlockPattern)] == 'F'
		if blk.forced {
			session.RekeyBytesThreshold.Store(uxlatForcedRekeyBytes)
		} else {
			session.RekeyBytesThreshold.Store(normal)
		}
		e0 := getEpoch()
		for i := 0; i < per; i++ {
			blk.lat = append(blk.lat, op(b*per+i))
		}
		blk.bumps = int(getEpoch()) - int(e0)
	}
	session.RekeyBytesThreshold.Store(normal)
	return out
}

// uxlatMedian and uxlatMean are the two numbers a block can stand for. The median ignores one
// slow operation; the mean is the block's total, so a stall on any operation of it counts.
func uxlatMedian(lat []time.Duration) time.Duration { return durPercentile(lat, 0.50) }

func uxlatMean(lat []time.Duration) time.Duration {
	if len(lat) == 0 {
		return 0
	}
	var sum time.Duration
	for _, d := range lat {
		sum += d
	}
	return sum / time.Duration(len(lat))
}

// uxlatBound is the most a forced block may cost against its baseline neighbour: a quarter
// more, plus a quarter of a millisecond for operations that take microseconds. Neighbouring
// blocks of one session differ by far less (2026-12-06, 30 runs: at most 0.4 ms without FUSE),
// and a ratchet that cost 1 ms would put every forced block over it.
func uxlatBound(base time.Duration) time.Duration {
	return base + base/4 + 250*time.Microsecond
}

// uxlatPairedVerdict compares each forced block with its baseline neighbour. A cost of the
// ratchet slows every forced block, so it shows in every pair. A slow stretch of the machine
// shows in the blocks it covers, whatever their arm. The run fails when the forced block is
// over the bound in more than half of the pairs. It also fails when the forced blocks did not
// rotate (the run proves nothing) or when the baseline blocks rotated about as much (it is no
// baseline). base and forced are the medians over the blocks of each arm, for the log.
func uxlatPairedVerdict(blocks []uxlatBlock, stat func([]time.Duration) time.Duration) (base, forced time.Duration, err error) {
	if len(blocks) == 0 || len(blocks)%len(uxlatBlockPattern) != 0 {
		return 0, 0, fmt.Errorf("a paired run needs whole groups of %d blocks, got %d", len(uxlatBlockPattern), len(blocks))
	}
	var baseStats, forcedStats []time.Duration
	baseBumps, forcedBumps, over, pairs := 0, 0, 0, 0
	for g := 0; g < len(blocks); g += len(uxlatBlockPattern) {
		// The pattern is B F F B: the neighbours are (g, g+1) and (g+3, g+2).
		for _, pair := range [][2]int{{g, g + 1}, {g + 3, g + 2}} {
			b, f := blocks[pair[0]], blocks[pair[1]]
			if b.forced || !f.forced {
				return 0, 0, errors.New("the blocks do not follow the pattern " + uxlatBlockPattern)
			}
			bs, fs := stat(b.lat), stat(f.lat)
			baseStats, forcedStats = append(baseStats, bs), append(forcedStats, fs)
			baseBumps, forcedBumps = baseBumps+b.bumps, forcedBumps+f.bumps
			pairs++
			if fs > uxlatBound(bs) {
				over++
			}
		}
	}
	base, forced = durPercentile(baseStats, 0.50), durPercentile(forcedStats, 0.50)
	switch {
	case forcedBumps < uxlatMinBumps:
		return base, forced, fmt.Errorf("forced rekey must actually rotate, got %d bumps", forcedBumps)
	case baseBumps*4 > forcedBumps:
		return base, forced, fmt.Errorf("the baseline blocks rotated %d times against %d in the forced blocks", baseBumps, forcedBumps)
	case over*2 > pairs:
		return base, forced, fmt.Errorf("forced rekey is over the bound in %d of %d pairs: forced=%s vs baseline=%s", over, pairs, forced, base)
	}
	return base, forced, nil
}

// uxlatPairedSmallFiles shares blocks*per small files Bob to Alice, then on Alice fetches and
// verifies each one (FUSE reads off the mount, non-FUSE PullFiles it), in one session, in blocks
// that alternate between the baseline and the forced ratchet. It returns the blocks.
func uxlatPairedSmallFiles(t *testing.T, fuse bool, blocks, per int) []uxlatBlock {
	t.Helper()
	uxlatHoldThreshold(t)

	var tp *TestPair
	if fuse {
		// Pure on-demand: the read, not the open, triggers (and ratchets) the fetch.
		t.Setenv("KEIBIDROP_PREFETCH_ON_OPEN", "0")
		tp = SetupFUSEPeerPair(t, 120*time.Second)
		waitForFUSEMount(t, tp.AliceMountDir, 15*time.Second)
	} else {
		tp = SetupPeerPair(t, false)
	}
	requireResilienceReady(t, tp)
	require := require.New(t)
	nFiles := blocks * per

	// Bob (the no-FUSE sharer in both modes) shares nFiles distinct small files.
	names := make([]string, nFiles)
	contents := make([][]byte, nFiles)
	for i := 0; i < nFiles; i++ {
		names[i] = fmt.Sprintf("uxfile_%05d.bin", i)
		contents[i] = uxlatPattern(i, uxlatSmallFileSize)
		require.NoError(os.WriteFile(filepath.Join(tp.BobSaveDir, names[i]), contents[i], 0644))
		require.NoError(tp.Bob.AddFile(filepath.Join(tp.BobSaveDir, names[i])))
	}
	// Wait for all files to be visible before timing, so the timed phase is data transfer only.
	for i := 0; i < nFiles; i++ {
		if fuse {
			WaitForFileOnMount(t, filepath.Join(tp.AliceMountDir, names[i]), 30*time.Second)
		} else {
			WaitForRemoteFile(t, tp.Alice.SyncTracker, names[i], 30*time.Second)
		}
	}

	return uxlatPaired(maxWriterEpoch(tp), blocks, per, func(i int) time.Duration {
		start := time.Now()
		var got []byte
		var err error
		if fuse {
			got, err = uxlatReadWhole(filepath.Join(tp.AliceMountDir, names[i]), uxlatSmallFileSize)
		} else {
			dst := filepath.Join(tp.AliceSaveDir, names[i])
			if err = tp.Alice.PullFile(names[i], dst); err == nil {
				got, err = os.ReadFile(dst)
			}
		}
		took := time.Since(start)
		require.NoErrorf(err, "fetch %s", names[i])
		require.Truef(bytes.Equal(contents[i], got), "content mismatch on %s", names[i])
		return took
	})
}

// uxlatPairedEdits rewrites ONE file in place on the sharer, blocks*per times (each revision
// the same byte length, the hard same-size case), and measures how long the peer takes to see
// each new content, in one session, in blocks that alternate between the baseline and the
// forced ratchet. It uses the non-FUSE re-share path (macFUSE same-size page-cache visibility
// is flaky on loopback), which exercises the identical session-layer ratchet. A fresh dst per
// pull attempt is mandatory: PullFile resume-skips a same-size file already on disk, which
// would otherwise serve the stale revision forever.
func uxlatPairedEdits(t *testing.T, blocks, per int) []uxlatBlock {
	t.Helper()
	uxlatHoldThreshold(t)
	tp := SetupPeerPair(t, false)
	requireResilienceReady(t, tp)
	require := require.New(t)

	const name = "uxlat_edited.bin"
	src := filepath.Join(tp.BobSaveDir, name)
	// Revision 0 establishes the file on both peers.
	require.NoError(os.WriteFile(src, uxlatRevision(0, uxlatSmallFileSize), 0644))
	require.NoError(tp.Bob.AddFile(src))
	WaitForRemoteFile(t, tp.Alice.SyncTracker, name, 30*time.Second)

	return uxlatPaired(maxWriterEpoch(tp), blocks, per, func(n int) time.Duration {
		i := n + 1
		// Same-size in-place edit on the sharer, then re-notify (AddFile upserts).
		require.NoError(os.WriteFile(src, uxlatRevision(i, uxlatSmallFileSize), 0644))
		require.NoError(tp.Bob.AddFile(src))

		editStart := time.Now()
		seen := false
		for attempt := 1; time.Since(editStart) < 30*time.Second; attempt++ {
			dst := filepath.Join(tp.AliceSaveDir, fmt.Sprintf("pulled_%04d_%04d.bin", i, attempt))
			if tp.Alice.PullFile(name, dst) == nil {
				if got, rerr := os.ReadFile(dst); rerr == nil && len(got) >= 8 &&
					binary.BigEndian.Uint64(got[:8]) == uint64(i) { //nolint:gosec // G115: i is a small counter
					seen = true
					break
				}
			}
			time.Sleep(3 * time.Millisecond)
		}
		took := time.Since(editStart)
		require.Truef(seen, "peer never saw edit revision %d within timeout", i)
		return took
	})
}

// uxlatForcedReconnect forces one re-handshake reconnect and blocks until both peers rebuild:
// only the initiator drives it, the responder's probe is a guarded no-op, both "reconnected:"
// events must fire. Callers must disableKeyUpdate before setup and wire watcher before the
// baseline transfer. Returns the reconnected instant so the caller times recovery.
func uxlatForcedReconnect(t *testing.T, tp *TestPair, watcher *reconnectWatcher) time.Time {
	t.Helper()
	initiator, responder := rekeyRoles(t, tp)
	require.False(t, responder.HealthMonitor.OnRekeyNeeded(), "responder (non-initiator) must not drive the reconnect")
	require.True(t, initiator.HealthMonitor.OnRekeyNeeded(), "initiator must drive the reconnect")
	watcher.awaitBoth(t, tp, 30*time.Second)
	return time.Now()
}

// TestUXLatency_ReconnectRecovery forces a reconnect and measures recovery from the reconnected
// event to the first successful post-reconnect round trip, asserting it is fast and intact.
//
// Forcing a reconnect uses OnRekeyNeeded, which only drops the sockets when the ratchet is
// disabled (the re-handshake fallback), so this exercises the re-handshake rotation and resume.
// The rotation is proven fired by both "reconnected:" events, not an epoch delta (the ratchet
// is off on this path, so the writer epoch stays at 0).
func TestUXLatency_ReconnectRecovery(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping reconnect-recovery latency in short mode")
	}

	t.Run("NoFUSE", func(t *testing.T) {
		disableKeyUpdate(t)
		tp := SetupPeerPair(t, false)
		requireResilienceReady(t, tp)
		tp.Alice.HealthMonitor.MaxFailures = 1
		tp.Bob.HealthMonitor.MaxFailures = 1
		watcher := watchReconnect(tp)

		// Baseline: the pre-reconnect session carries data.
		rekeyRoundTrip(t, tp.Bob, tp.BobSaveDir, tp.Alice, tp.AliceSaveDir,
			"pre-reconnect.bin", []byte("baseline transfer before the forced reconnect"))

		at := uxlatForcedReconnect(t, tp, watcher)
		// Recovery: reconnected event -> first successful post-reconnect round trip.
		rekeyRoundTrip(t, tp.Bob, tp.BobSaveDir, tp.Alice, tp.AliceSaveDir,
			"post-reconnect.bin", []byte("data after the reconnect proves the rotated session carries bytes"))
		recovery := time.Since(at)

		require.Lessf(t, recovery, 10*time.Second, "NoFUSE reconnect recovery %s too slow", recovery)
		t.Logf("NoFUSE reconnect recovery (reconnected-event -> first data): %s", recovery)
	})

	t.Run("FUSE", func(t *testing.T) {
		skipIfNoFUSE(t)
		disableKeyUpdate(t)
		tp := SetupFUSEPeerPair(t, 90*time.Second)
		waitForFUSEMount(t, tp.AliceMountDir, 15*time.Second)
		requireResilienceReady(t, tp)
		tp.Alice.HealthMonitor.MaxFailures = 1
		tp.Bob.HealthMonitor.MaxFailures = 1
		watcher := watchReconnect(tp)

		// Baseline: Bob (no-FUSE) shares, Alice sees it materialize on her mount.
		rekeyRoundTripToMount(t, tp.Bob, tp.BobSaveDir, tp.AliceMountDir,
			"pre-reconnect.txt", []byte("baseline mount receive before the forced reconnect"))

		at := uxlatForcedReconnect(t, tp, watcher)
		rekeyRoundTripToMount(t, tp.Bob, tp.BobSaveDir, tp.AliceMountDir,
			"post-reconnect.txt", []byte("data after the reconnect materializes on the FUSE mount"))
		recovery := time.Since(at)

		require.Lessf(t, recovery, 10*time.Second, "FUSE reconnect recovery %s too slow", recovery)
		t.Logf("FUSE reconnect recovery (reconnected-event -> first mount materialize): %s", recovery)
	})
}

// uxlatCheck logs the two arms of a paired run and fails the test on a bad verdict.
func uxlatCheck(t *testing.T, what string, blocks []uxlatBlock, stat func([]time.Duration) time.Duration) {
	t.Helper()
	base, forced, err := uxlatPairedVerdict(blocks, stat)
	ops, bumps := 0, 0
	for _, b := range blocks {
		ops += len(b.lat)
		if b.forced {
			bumps += b.bumps
		}
	}
	t.Logf("%s over %d operations in %d blocks of one session: baseline=%s, forced=%s (%d ratchets)",
		what, ops, len(blocks), base, forced, bumps)
	// Every block, in the order it ran: a failure on another machine can be read from the log.
	var line strings.Builder
	for _, b := range blocks {
		arm := "B"
		if b.forced {
			arm = "F"
		}
		fmt.Fprintf(&line, " %s=%s", arm, stat(b.lat).Round(time.Microsecond))
	}
	t.Logf("%s blocks:%s", what, line.String())
	require.NoError(t, err)
}

// TestUXLatency_InteractiveFirstByte measures the latency to open and read the first block of
// many small files with the ratchet forced versus a baseline, in one session, and asserts that
// the forced blocks stay within the bound of their baseline neighbours.
func TestUXLatency_InteractiveFirstByte(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping interactive-first-byte latency in short mode")
	}
	t.Run("NoFUSE", func(t *testing.T) {
		uxlatCheck(t, "first-byte p50", uxlatPairedSmallFiles(t, false, 8, 10), uxlatMedian)
	})
	t.Run("FUSE", func(t *testing.T) {
		skipIfNoFUSE(t)
		uxlatCheck(t, "first-byte p50", uxlatPairedSmallFiles(t, true, 8, 10), uxlatMedian)
	})
}

// TestUXLatency_ManySmallFiles syncs a burst of many small files with the ratchet forced versus
// a baseline, in one session, and asserts on the mean time per file of each block: a
// per-rotation stall or a forced flush would inflate every forced block. FUSE mount ops are
// heavier per file, so it uses a smaller burst.
func TestUXLatency_ManySmallFiles(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping many-small-files latency in short mode")
	}
	t.Run("NoFUSE", func(t *testing.T) {
		uxlatCheck(t, "burst mean per file", uxlatPairedSmallFiles(t, false, 12, 25), uxlatMean)
	})
	t.Run("FUSE", func(t *testing.T) {
		skipIfNoFUSE(t)
		uxlatCheck(t, "burst mean per file", uxlatPairedSmallFiles(t, true, 16, 10), uxlatMean)
	})
}

// TestUXLatency_LiveEditPropagation repeatedly edits one file in place on the sharer with the
// ratchet forced versus a baseline, in one session, and asserts that the edit-to-visible
// latency of the forced blocks stays within the bound of their baseline neighbours.
func TestUXLatency_LiveEditPropagation(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live-edit-propagation latency in short mode")
	}
	uxlatCheck(t, "edit-to-visible p50", uxlatPairedEdits(t, 8, 5), uxlatMedian)
}

// TestUXLatency_PairedVerdict pins the verdict of a paired run: a cost on every forced block
// fails, and a slow stretch of the machine, wherever it falls, does not.
func TestUXLatency_PairedVerdict(t *testing.T) {
	const ms = time.Millisecond
	type tc struct {
		name   string
		blocks []uxlatBlock
		pass   bool
	}
	// run gives every baseline block the time base and every forced block the time forced, 5
	// operations per block, 10 ratchets per forced block. The blocks from..to (1-based, 0 for
	// none) then take slow times as long, whatever their arm.
	run := func(n int, base, forced time.Duration, from, to int, slow time.Duration) []uxlatBlock {
		blocks := make([]uxlatBlock, n)
		for b := range blocks {
			blk := uxlatBlock{forced: uxlatBlockPattern[b%len(uxlatBlockPattern)] == 'F'}
			d := base
			if blk.forced {
				d, blk.bumps = forced, 10
			}
			if from <= b+1 && b+1 <= to {
				d *= slow
			}
			for range 5 {
				blk.lat = append(blk.lat, d)
			}
			blocks[b] = blk
		}
		return blocks
	}
	few := run(8, ms, ms, 0, 0, 1)
	for i := range few {
		few[i].bumps = 0
	}
	few[1].bumps = uxlatMinBumps - 1
	noBaseline := run(8, ms, ms, 0, 0, 1)
	for i := range noBaseline {
		noBaseline[i].bumps = 10
	}

	cases := []tc{
		{"quiet machine", run(8, ms, ms+50*time.Microsecond, 0, 0, 1), true},
		{"forced at the bound in every pair", run(8, ms, uxlatBound(ms), 0, 0, 1), true},
		{"forced 1 µs over the bound in every pair", run(8, ms, uxlatBound(ms)+time.Microsecond, 0, 0, 1), false},
		{"every forced block costs 1 ms more", run(12, ms, 2*ms, 0, 0, 1), false},
		{"every forced block costs 1 ms more on a 2 ms operation", run(16, 2*ms, 3*ms, 0, 0, 1), false},
		{"a forced arm twice as slow on a slow machine", run(8, 10*ms, 20*ms, 0, 0, 1), false},
		{"the forced blocks did not rotate", few, false},
		{"the baseline blocks rotate as much as the forced ones", noBaseline, false},
		{"blocks that are not whole groups", run(6, ms, ms, 0, 0, 1), false},
		{"no blocks", nil, false},
	}
	// One slow stretch, ten times slower, over any run of neighbouring blocks: it covers a
	// forced block without its baseline neighbour in at most half of the pairs.
	for _, n := range []int{8, 12, 16} {
		for from := 1; from <= n; from++ {
			for to := from; to <= n; to++ {
				cases = append(cases, tc{fmt.Sprintf("%d blocks, blocks %d to %d ten times slower", n, from, to),
					run(n, ms, ms+50*time.Microsecond, from, to, 10), true})
			}
		}
	}
	testkit.RunTable(t, cases, func(c tc) string { return c.name }, func(t *testing.T, c tc) error {
		for _, stat := range []func([]time.Duration) time.Duration{uxlatMedian, uxlatMean} {
			if _, _, err := uxlatPairedVerdict(c.blocks, stat); (err == nil) != c.pass {
				return fmt.Errorf("want pass=%v, got err=%v", c.pass, err)
			}
		}
		return nil
	})
}
