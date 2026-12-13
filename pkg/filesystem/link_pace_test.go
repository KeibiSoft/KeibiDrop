// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !android

// ABOUTME: Read-ahead spans follow the link, every byte still moves once, and a
// ABOUTME: window fetch the window no longer wants ends its transfer at once.

package filesystem

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
)

// pacedProvider serves content on a miss lane and on bulk lanes and records each
// request by lane. With hold set, a bulk fetch waits for hold or for its lane
// to end. Like the real gRPC stream, it ignores ReadAt's context: only the
// context its lane was opened with ends a fetch in flight.
type pacedProvider struct {
	content     []byte
	mu          sync.Mutex
	demand      []int64 // request sizes, miss lane
	bulk        []int64 // request sizes, bulk lanes
	demandBytes atomic.Int64
	bulkBytes   atomic.Int64
	bulkOpens   atomic.Int64
	hold        chan struct{}
	started     chan struct{} // one value per held bulk fetch that began
	ended       chan struct{} // one value per held bulk fetch whose lane ended
}

func (p *pacedProvider) OpenRemoteFile(context.Context, uint64, string) (types.RemoteFileStream, error) {
	return &pacedStream{p: p}, nil
}

func (p *pacedProvider) OpenRemoteFileBulk(ctx context.Context, _ uint64, _ string) (types.RemoteFileStream, error) {
	p.bulkOpens.Add(1)
	return &pacedStream{p: p, bulk: true, lane: ctx}, nil
}

func (p *pacedProvider) StreamFile(context.Context, string, uint64) (types.StreamFileReceiver, error) {
	return nil, errors.New("not used")
}

func (p *pacedProvider) sizes() (demand, bulk []int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]int64(nil), p.demand...), append([]int64(nil), p.bulk...)
}

type pacedStream struct {
	p    *pacedProvider
	bulk bool
	lane context.Context
}

func (s *pacedStream) ReadAt(_ context.Context, off, size int64) ([]byte, error) {
	p := s.p
	p.mu.Lock()
	if s.bulk {
		p.bulk = append(p.bulk, size)
	} else {
		p.demand = append(p.demand, size)
	}
	hold := p.hold
	p.mu.Unlock()
	if s.bulk && hold != nil {
		p.started <- struct{}{}
		select {
		case <-hold:
		case <-s.lane.Done():
			p.ended <- struct{}{}
			return nil, s.lane.Err()
		}
	}
	end := min(off+size, int64(len(p.content)))
	if s.bulk {
		p.bulkBytes.Add(end - off)
	} else {
		p.demandBytes.Add(end - off)
	}
	return append([]byte(nil), p.content[off:end]...), nil
}

func (s *pacedStream) Close() error { return nil }

func windowIdle(f *File) bool {
	f.raMu.Lock()
	busy := f.raPrefetching
	f.raMu.Unlock()
	return !busy && inflightEmpty(f)
}

// readStreamStart reads [0, upTo) in 1 MiB reads: past the midpoint of block 0
// the stream is proven and the window starts.
func readStreamStart(t *testing.T, root *Dir, fh uint64, content []byte, upTo int64) {
	t.Helper()
	buf := make([]byte, 1<<20)
	for off := int64(0); off < upTo; off += int64(len(buf)) {
		n := root.Read("/f.bin", buf, off, fh)
		require.Equal(t, len(buf), n, "read at %d", off)
		require.True(t, bytes.Equal(buf, content[off:off+int64(n)]), "bytes at %d", off)
	}
}

// A span is what the link delivers in spanLandTarget, in whole units, between
// one unit and one block; with no sample yet it is a whole block.
func TestWindowSpan_FollowsTheLink(t *testing.T) {
	for _, c := range []struct {
		name string
		rate uint64
		want int64
	}{
		{"no sample yet", 0, int64(ReadAheadBlock)},
		{"LAN", 100 << 20, int64(ReadAheadBlock)},
		{"a block lands in the target", 8 << 20, int64(ReadAheadBlock)},
		{"3 MiB/s, the free relay lane after a burst", 3 << 20, 6 << 20},
		{"1 MiB/s", 1 << 20, 2 << 20},
		{"64 KiB/s", 64 << 10, int64(ProbeFetch)},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := &Dir{}
			d.linkRate.Store(c.rate)
			require.Equal(t, c.want, d.windowSpan())
		})
	}
}

// The rate is a running average kept on the root; small fetches, mostly a
// round trip, do not count.
func TestNoteDelivery_AveragesOnTheRoot(t *testing.T) {
	root := &Dir{}
	root.Root = root
	child := &Dir{Root: root}
	child.noteDelivery(512<<10, time.Second)
	require.Zero(t, root.linkRate.Load(), "a fetch under rateSampleMin is not a sample")
	child.noteDelivery(4<<20, time.Second)
	require.Equal(t, uint64(4<<20), root.linkRate.Load(), "the first sample sets the rate")
	child.noteDelivery(2<<20, 2*time.Second) // 1 MiB/s
	require.Equal(t, uint64(4<<20-1<<20+256<<10), root.linkRate.Load(), "a quarter of the way to the new sample")
	require.Zero(t, child.linkRate.Load(), "the rate lives on the root")
	child.noteDelivery(2<<20, 0)
	require.NotZero(t, root.linkRate.Load(), "a zero duration counts as 1 ms")
}

// On a slow link the window asks for small spans, so a read that meets one in
// flight waits seconds, not minutes; every byte still moves once.
func TestReadAhead_SlowLinkFetchesSmallSpans(t *testing.T) {
	testkit.Swap(t, fetchTook, func(time.Time) time.Duration { return 2 * time.Second })
	content := makePattern(4 * int(ReadAheadBlock))
	prov := &pacedProvider{content: content}
	root, fh, cleanup := newReadAheadFileWith(t, int64(len(content)), prov)
	defer cleanup()
	root.ReadAheadWindowBlocks = 4
	f := root.OpenFileHandlers[fh].File
	readStreamStart(t, root, fh, content, 9<<20) // 2 MiB probes in 2 s each: 1 MiB/s
	waitFor(t, 10*time.Second, func() bool { return windowIdle(f) })

	require.Equal(t, int64(2<<20), root.windowSpan(), "1 MiB/s lands 2 MiB in the target")
	_, bulk := prov.sizes()
	require.NotEmpty(t, bulk, "the window fetched")
	for _, n := range bulk {
		require.LessOrEqual(t, n, int64(2<<20), "a window span larger than the link lands in the target")
	}
	require.Equal(t, int64(len(content)), prov.demandBytes.Load()+prov.bulkBytes.Load(), "every byte moved once")
	require.True(t, f.Bitmap.HasRange(0, len(content)), "the whole file landed")
}

// On a fast link the window still asks for whole blocks: nothing changes there.
func TestReadAhead_FastLinkFetchesWholeBlocks(t *testing.T) {
	testkit.Swap(t, fetchTook, func(time.Time) time.Duration { return 20 * time.Millisecond })
	content := makePattern(4 * int(ReadAheadBlock))
	prov := &pacedProvider{content: content}
	root, fh, cleanup := newReadAheadFileWith(t, int64(len(content)), prov)
	defer cleanup()
	root.ReadAheadWindowBlocks = 4
	f := root.OpenFileHandlers[fh].File
	readStreamStart(t, root, fh, content, 9<<20)
	waitFor(t, 10*time.Second, func() bool { return windowIdle(f) })

	_, bulk := prov.sizes()
	whole := 0
	for _, n := range bulk {
		if n == int64(ReadAheadBlock) {
			whole++
		}
	}
	require.Equal(t, 3, whole, "blocks 1 to 3 went out as whole blocks: %v", bulk)
	require.Equal(t, int64(len(content)), prov.demandBytes.Load()+prov.bulkBytes.Load(), "every byte moved once")
}

// A window fetch whose context ends stops at once: its lane's stream is ended,
// since a stream cannot drop one request, and the next fetch opens a new lane.
// A cancel is not a failure, so the pool keeps its lanes' route.
func TestStreamPool_ACancelledWindowFetchEndsItsLane(t *testing.T) {
	prov := &pacedProvider{content: makePattern(4 << 20), hold: make(chan struct{}),
		started: make(chan struct{}, 4), ended: make(chan struct{}, 4)}
	pool, err := NewStreamPool(prov, context.Background(), 1, "/f.bin", 1)
	require.NoError(t, err)
	defer pool.Close()

	ctx, cancel := context.WithCancel(context.Background())
	res := make(chan error, 1)
	go func() { _, err := pool.readAtLane(ctx, 0, 0, 2<<20); res <- err }()
	select {
	case <-prov.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the window fetch did not start")
	}
	cancel()
	select {
	case err := <-res:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("the cancelled window fetch kept waiting for its transfer")
	}
	select {
	case <-prov.ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the lane's stream was not ended, so the transfer goes on")
	}
	require.False(t, pool.bulkFailed.Load(), "a cancel is not a failure")

	close(prov.hold)
	got, err := pool.readAtLane(context.Background(), 0, 0, 2<<20)
	require.NoError(t, err)
	require.Equal(t, prov.content[:2<<20], got)
	require.Equal(t, int64(2), prov.bulkOpens.Load(), "the next fetch opened a new lane")
}

// A seek ends the window's transfer in flight, so the link is free for the read
// that jumped: the fast abort the window promised, now real.
func TestReadAhead_ASeekStopsTheWindowTransfer(t *testing.T) {
	content := makePattern(4 * int(ReadAheadBlock))
	prov := &pacedProvider{content: content, hold: make(chan struct{}),
		started: make(chan struct{}, 16), ended: make(chan struct{}, 16)}
	root, fh, cleanup := newReadAheadFileWith(t, int64(len(content)), prov)
	defer cleanup()
	root.ReadAheadWindowBlocks = 1 // a jump of two blocks is a seek
	f := root.OpenFileHandlers[fh].File
	// The eighth read proves the stream and starts the window on units 8 to 16
	// MiB, which the provider holds; a ninth read would wait on that span.
	readStreamStart(t, root, fh, content, 8<<20)
	select {
	case <-prov.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the window did not start")
	}

	buf := make([]byte, 1<<20)
	off := 3 * int64(ReadAheadBlock)
	require.Equal(t, len(buf), root.Read("/f.bin", buf, off, fh), "the read after the seek")
	require.True(t, bytes.Equal(buf, content[off:off+int64(len(buf))]))
	select {
	case <-prov.ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the seek left the window's transfer running on the link")
	}
	close(prov.hold)
	waitFor(t, 10*time.Second, func() bool { return windowIdle(f) })
}
