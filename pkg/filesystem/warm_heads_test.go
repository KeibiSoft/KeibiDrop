// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: Heads in the warm batch: on a far link a walk of a directory warms
// ABOUTME: the first fetch unit of its bigger files; the LAN stays as it was.

package filesystem

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
)

// The head budget follows the round trip: none on a LAN, twice the
// bandwidth-delay product on a far link, between the small-file budget and
// WarmHeadMaxBudget, and no heads when the fetch unit is not ProbeFetch.
func TestWarmPlan_ScalesWithTheRoundTrip(t *testing.T) {
	type c struct {
		rtt          time.Duration
		unit         int64
		head, budget int64
	}
	twoBDP := func(sec float64) int64 { return 2 * int64(float64(warmHeadRate)*sec) }
	testkit.RunTable(t, []c{
		{0, ProbeFetch, 0, WarmBatchBudget},
		{5 * time.Millisecond, ProbeFetch, 0, WarmBatchBudget},
		{15 * time.Millisecond, ProbeFetch, ProbeFetch, WarmBatchBudget},
		{100 * time.Millisecond, ProbeFetch, ProbeFetch, twoBDP(0.1)},
		{190 * time.Millisecond, ProbeFetch, ProbeFetch, twoBDP(0.19)},
		{2 * time.Second, ProbeFetch, ProbeFetch, WarmHeadMaxBudget},
		{190 * time.Millisecond, ReadAheadBlock, 0, WarmBatchBudget},
	}, func(x c) string { return fmt.Sprintf("%s/%d", x.rtt, x.unit) }, func(t *testing.T, x c) error {
		head, budget := warmPlan(x.rtt, x.unit)
		if head != x.head || budget != x.budget {
			return fmt.Errorf("warmPlan(%s, %d) = %d, %d; want %d, %d", x.rtt, x.unit, head, budget, x.head, x.budget)
		}
		return nil
	})
}

// headBatchProvider serves ReadBatchHeads like the real server: each file in
// 512 KiB frames up to maxFileBytes, file_done on the last.
type headBatchProvider struct {
	*warmBatchProvider
	lastHead atomic.Int64
	headCall atomic.Int64
}

func (p *headBatchProvider) ReadBatchHeads(_ context.Context, paths []string, maxBytes, maxFileBytes uint64) (types.BatchFrameReceiver, error) {
	p.headCall.Add(1)
	p.lastHead.Store(int64(maxFileBytes))
	p.mu.Lock()
	p.lastPaths = append([]string(nil), paths...)
	p.mu.Unlock()
	const frame = 512 * 1024
	var frames []types.BatchFrame
	var sent uint64
	for _, path := range paths {
		if sent >= maxBytes {
			break
		}
		data := p.files[path]
		limit := uint64(len(data))
		if maxFileBytes > 0 && maxFileBytes < limit {
			limit = maxFileBytes
		}
		for off := uint64(0); off < limit; off += frame {
			end := min(off+frame, limit)
			frames = append(frames, types.BatchFrame{Path: path, Offset: off, Data: data[off:end], TotalSize: uint64(len(data)), FileDone: end >= limit})
		}
		sent += limit
	}
	return &fakeBatchReceiver{p: p.warmBatchProvider, frames: frames}, nil
}

// farRoot is a warm root on a link with the given round trip, the read-ahead
// window on (so the fetch unit is ProbeFetch) and heads switched on
// (KEIBIDROP_WARM_HEADS=1).
func farRoot(t *testing.T, p *warmBatchProvider, provider types.FileStreamProvider, rtt time.Duration) *Dir {
	t.Helper()
	root := newWarmRoot(t, p, plainStat)
	root.ReadAheadWindowBlocks = 4
	root.SetStreamProvider(func() types.FileStreamProvider { return provider })
	root.SetLinkRTT(func() time.Duration { return rtt })
	root.warmHeadsOn = true
	return root
}

// Heads are off unless switched on: on a far link a walk of bigger files then
// warms nothing, and a small file warms its small siblings only.
func TestWarmHeads_OffUnlessSwitchedOn(t *testing.T) {
	p := &warmBatchProvider{files: headFiles()}
	hp := &headBatchProvider{warmBatchProvider: p}
	root := farRoot(t, p, hp, 190*time.Millisecond)
	root.warmHeadsOn = false

	root.maybeWarmDir("/tree/a.bin", 5<<20)
	root.maybeWarmDir("/tree/b.bin", 5<<20+1) // a walk on a far link
	testkit.Eventually(t, 5*time.Second, 5*time.Millisecond, warmSettled(root, "/tree"), "any warm batch settles")
	if hp.headCall.Load() != 0 || p.batchCalls.Load() != 0 {
		t.Fatalf("a walk of bigger files warmed with heads off: head calls %d, batches %d", hp.headCall.Load(), p.batchCalls.Load())
	}

	root.maybeWarmDir("/tree/e.txt", 10*1024)
	testkit.Eventually(t, 5*time.Second, 5*time.Millisecond, warmSettled(root, "/tree"), "the warm batch settles")
	if hp.headCall.Load() != 0 {
		t.Fatal("a small file's batch asked for heads with the switch off")
	}
	if remoteFile(t, root, "/tree/f.txt").WireBytes.Load() == 0 {
		t.Fatal("the small sibling must still warm")
	}
	for _, path := range []string{"/tree/a.bin", "/tree/c.bin", "/tree/d.bin"} {
		if remoteFile(t, root, path).WireBytes.Load() != 0 {
			t.Fatalf("%s warmed with heads off", path)
		}
	}
}

func headFiles() map[string][]byte {
	return map[string][]byte{
		"/tree/a.bin":   makePattern(5 << 20),
		"/tree/b.bin":   makePattern(5<<20 + 1),
		"/tree/c.bin":   makePattern(3 << 20),
		"/tree/d.bin":   makePattern(1 << 20), // under one unit: its head is the whole file
		"/tree/e.txt":   makePattern(10 * 1024),
		"/tree/f.txt":   makePattern(12 * 1024),
		"/other/x.bin":  makePattern(5 << 20),
		"/other/y.bin":  makePattern(5 << 20),
		"/other/z.txt":  makePattern(9 * 1024),
		"/random/r.bin": makePattern(5 << 20),
	}
}

// On a far link a second cold first read in a folder is a walk: the batch lands
// the first unit of each bigger sibling and the small ones whole, and no byte
// past the heads.
func TestWarmHeads_AWalkOnAFarLinkWarmsTheFirstUnit(t *testing.T) {
	p := &warmBatchProvider{files: headFiles()}
	hp := &headBatchProvider{warmBatchProvider: p}
	root := farRoot(t, p, hp, 190*time.Millisecond)

	root.maybeWarmDir("/tree/a.bin", 5<<20) // the first cold read: not a walk yet
	if hp.headCall.Load() != 0 || p.batchCalls.Load() != 0 {
		t.Fatal("a lone cold read of a bigger file must not warm")
	}
	root.maybeWarmDir("/tree/b.bin", 5<<20+1)
	testkit.Eventually(t, 5*time.Second, 5*time.Millisecond, warmSettled(root, "/tree"), "the warm batch settles")

	if got := hp.lastHead.Load(); got != ProbeFetch {
		t.Fatalf("asked for heads of %d bytes, want one fetch unit %d", got, ProbeFetch)
	}
	files := headFiles()
	for path, want := range map[string]int64{"/tree/a.bin": ProbeFetch, "/tree/c.bin": ProbeFetch, "/tree/d.bin": 1 << 20, "/tree/e.txt": 10 * 1024, "/tree/f.txt": 12 * 1024} {
		f := remoteFile(t, root, path)
		if !f.Bitmap.HasRange(0, int(want)) {
			t.Fatalf("%s: the first %d bytes are not marked", path, want)
		}
		if size := int64(len(files[path])); want < size && f.Bitmap.HasRange(want, int(size-want)) {
			t.Fatalf("%s: bytes past the head are marked", path)
		}
		if got := f.WireBytes.Load(); got != uint64(want) {
			t.Fatalf("%s: %d bytes on the wire, want %d", path, got, want)
		}
	}
	if f := remoteFile(t, root, "/tree/b.bin"); f.WireBytes.Load() != 0 {
		t.Fatal("the trigger file is its own reader's to fetch")
	}
	if got := root.warmHeads.Load(); got != 2 {
		t.Fatalf("warmHeads = %d, want 2 (a.bin and c.bin)", got)
	}
	if got := p.readAtCalls.Load(); got != 0 {
		t.Fatalf("per-file fetches = %d, want 0", got)
	}
}

// The LAN and random access stay as before: on a near link a walk warms only
// the small files, and on a far link two cold reads in different directories
// warm nothing of the bigger files.
func TestWarmHeads_TheLANAndRandomOpensStayAsBefore(t *testing.T) {
	t.Run("a walk on a near link", func(t *testing.T) {
		p := &warmBatchProvider{files: headFiles()}
		hp := &headBatchProvider{warmBatchProvider: p}
		root := farRoot(t, p, hp, 2*time.Millisecond)
		root.maybeWarmDir("/tree/e.txt", 10*1024)
		root.maybeWarmDir("/tree/f.txt", 12*1024)
		testkit.Eventually(t, 5*time.Second, 5*time.Millisecond, warmSettled(root, "/tree"), "the warm batch settles")
		if hp.headCall.Load() != 0 {
			t.Fatal("a near link must not ask for heads")
		}
		for _, path := range []string{"/tree/a.bin", "/tree/c.bin", "/tree/d.bin"} {
			if remoteFile(t, root, path).WireBytes.Load() != 0 {
				t.Fatalf("%s warmed on a near link", path)
			}
		}
	})
	t.Run("random opens on a far link", func(t *testing.T) {
		p := &warmBatchProvider{files: headFiles()}
		hp := &headBatchProvider{warmBatchProvider: p}
		root := farRoot(t, p, hp, 190*time.Millisecond)
		root.maybeWarmDir("/tree/a.bin", 5<<20)
		root.maybeWarmDir("/other/x.bin", 5<<20)
		root.maybeWarmDir("/random/r.bin", 5<<20)
		if hp.headCall.Load() != 0 || p.batchCalls.Load() != 0 {
			t.Fatal("cold reads in different directories are not a walk")
		}
	})
}

// A peer that predates heads sends each file whole: the claim keeps its first
// unit and marks nothing past it.
func TestWarmHeads_AnOlderPeerSendsWholeFiles(t *testing.T) {
	p := &warmBatchProvider{files: headFiles()}
	root := farRoot(t, p, p, 190*time.Millisecond) // no ReadBatchHeads
	root.maybeWarmDir("/tree/c.bin", 3<<20)
	root.maybeWarmDir("/tree/b.bin", 5<<20+1)
	testkit.Eventually(t, 5*time.Second, 5*time.Millisecond, warmSettled(root, "/tree"), "the warm batch settles")
	f := remoteFile(t, root, "/tree/a.bin")
	if !f.Bitmap.HasRange(0, ProbeFetch) {
		t.Fatal("the first unit of a.bin is not marked")
	}
	if f.Bitmap.HasRange(ProbeFetch, 512*1024) {
		t.Fatal("bytes past the first unit are marked")
	}
}
