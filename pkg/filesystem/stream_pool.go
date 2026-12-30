// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: Stream pool for parallel gRPC reads on a single file.
// ABOUTME: Shards blocking misses across N streams; the read-ahead window gets its own lane.

package filesystem

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/KeibiSoft/KeibiDrop/pkg/types"
)

// StreamPool holds N parallel gRPC streams for a single file, and bulkLanes
// more on the provider's bulk lane, each opened on its first read-ahead fetch.
// FUSE reads pick a stream by block index. This removes lock contention between
// concurrent readahead requests.
type StreamPool struct {
	streams []types.RemoteFileStream
	size    int

	provider  types.FileStreamProvider
	ctx       context.Context
	cancel    context.CancelFunc // Close ends every wait on the pool's streams with it, before any lock.
	inode     uint64
	path      string
	mu        sync.Mutex
	bulk      [bulkLanes]types.RemoteFileStream // The window's lanes; nil until a fetch uses one.
	bulkStop  [bulkLanes]context.CancelFunc     // Ends a lane's stream: its fetch in flight fails at once.
	bulkSeq   [bulkLanes]uint64                 // When each lane opened, in bulkOpens.
	bulkOpens uint64                            // Lanes opened so far.
	closed    bool
	// gen is the session's lane generation the pool opened on (Dir.lanes).
	gen atomic.Uint64
	// bulkFailed: a window fetch failed on this pool, so the lanes it opened
	// since ride the lane that survived (QUIC when TCP died).
	bulkFailed atomic.Bool
}

// bulkLanes is how many window fetches can be in flight on the bulk lane, one
// stream each: a stream carries one request at a time, and two let the next
// request overlap the transfer before it.
const bulkLanes = 2

// NewStreamPool opens n parallel gRPC streams for the given file.
// On partial failure, it closes the already-open streams.
func NewStreamPool(provider types.FileStreamProvider, ctx context.Context, inode uint64, path string, n int) (*StreamPool, error) {
	ctx, cancel := context.WithCancel(ctx) // the pool's own: Close cancels it first
	streams := make([]types.RemoteFileStream, n)
	for i := range streams {
		s, err := provider.OpenRemoteFile(ctx, inode, path)
		if err != nil {
			cancel()
			for j := 0; j < i; j++ {
				_ = streams[j].Close()
			}
			return nil, err
		}
		streams[i] = s
	}
	return &StreamPool{streams: streams, size: n, provider: provider, ctx: ctx, cancel: cancel, inode: inode, path: path}, nil
}

// ReadAt routes the request to a stream selected by read-ahead block index.
// Consecutive 16 MiB blocks land on different streams, so parallel misses
// pipeline across the pool. Sharding by chunk index would map every
// block-aligned fetch (the only kind the on-demand path issues) to stream 0
// and serialize them on one stream. Any stream can serve any offset, so this
// is pure load distribution. Singleflight above this layer already collapses
// concurrent reads of the same unit, so one stream per block adds no
// contention.
func (p *StreamPool) ReadAt(ctx context.Context, offset int64, size int64) ([]byte, error) {
	idx := int(offset/ReadAheadBlock) % p.size
	return p.streams[idx].ReadAt(ctx, offset, size)
}

// ReadAtBulk serves a predicted fetch, the read-ahead window, on the
// provider's bulk lane: a miss the reader waits on never queues behind a
// window fetch on one stream, and on a split session the QUIC lane stays with
// the miss while the window rides TCP. Consecutive blocks take alternate lanes.
// A provider without the lane serves the fetch from the pool. The window itself
// calls readAtLane with its own count of spans, so spans smaller than a block
// alternate too.
func (p *StreamPool) ReadAtBulk(ctx context.Context, offset int64, size int64) ([]byte, error) {
	return p.readAtLane(ctx, int(offset/ReadAheadBlock)%bulkLanes, offset, size)
}

// readAtLane is ReadAtBulk on a lane the caller picked. When ctx ends first (a
// seek, the window's range stopping) the lane's stream is ended, because a
// stream cannot drop one request: the transfer stops at once and the link is
// free for the read that waits. The next window fetch opens a new lane. A
// cancel is not a failure: the pool keeps its lanes' route.
func (p *StreamPool) readAtLane(ctx context.Context, lane int, offset int64, size int64) ([]byte, error) {
	lane %= bulkLanes
	s, opens := p.bulkStream(lane)
	if s == nil {
		return p.ReadAt(ctx, offset, size)
	}
	type result struct {
		data []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		data, err := s.ReadAt(ctx, offset, size)
		done <- result{data, err}
	}()
	finish := func(r result) ([]byte, error) {
		if r.err != nil {
			p.dropBulk(opens)
		}
		return r.data, r.err
	}
	select {
	case r := <-done:
		return finish(r)
	case <-ctx.Done():
		select {
		case r := <-done: // it landed as the cancel came: keep the bytes
			return finish(r)
		default:
		}
		p.endBulkLane(lane, s)
		return nil, ctx.Err()
	}
}

// endBulkLane ends lane if it still holds s: its context first, so a fetch in
// flight on it returns at once, then its Close.
func (p *StreamPool) endBulkLane(lane int, s types.RemoteFileStream) {
	p.mu.Lock()
	var stop context.CancelFunc
	if p.bulk[lane] == s {
		stop = p.bulkStop[lane]
		p.bulk[lane], p.bulkStop[lane] = nil, nil
	}
	p.mu.Unlock()
	if stop == nil {
		return // already ended or replaced: the fetch ends with that
	}
	stop()
	_ = s.Close()
}

// dropBulk closes the window lanes opened before a failed fetch began (opens):
// they ride one connection, so when it dies they all do. The next window fetch
// opens new ones, on QUIC when TCP is down.
func (p *StreamPool) dropBulk(opens uint64) {
	p.bulkFailed.Store(true)
	var dead [bulkLanes]types.RemoteFileStream
	var stops [bulkLanes]context.CancelFunc
	p.mu.Lock()
	for i, s := range p.bulk {
		if s != nil && p.bulkSeq[i] <= opens {
			dead[i], stops[i] = s, p.bulkStop[i]
			p.bulk[i], p.bulkStop[i] = nil, nil
		}
	}
	p.mu.Unlock()
	endLanes(dead, stops)
}

// leaveBulk ends every window lane: the fetches in flight on them fail at once,
// and the next window fetch opens new ones.
func (p *StreamPool) leaveBulk() {
	p.mu.Lock()
	dead, stops := p.bulk, p.bulkStop
	p.bulk, p.bulkStop = [bulkLanes]types.RemoteFileStream{}, [bulkLanes]context.CancelFunc{}
	p.mu.Unlock()
	endLanes(dead, stops)
}

func endLanes(lanes [bulkLanes]types.RemoteFileStream, stops [bulkLanes]context.CancelFunc) {
	for i, s := range lanes {
		if s != nil {
			_ = s.Close()
		}
		if stops[i] != nil {
			stops[i]()
		}
	}
}

// bulkStream returns a window lane, opening it on first use, and bulkOpens. It
// is opened late because most opens never stream far enough for the window to
// fire.
func (p *StreamPool) bulkStream(lane int) (types.RemoteFileStream, uint64) {
	opener, ok := p.provider.(types.BulkReadOpener)
	if !ok {
		return nil, 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, 0
	}
	if p.bulk[lane] == nil {
		lctx, stop := context.WithCancel(p.ctx)
		s, err := opener.OpenRemoteFileBulk(lctx, p.inode, p.path)
		if err != nil {
			stop()
			return nil, 0 // This fetch takes the pool; the next one tries again.
		}
		p.bulkOpens++
		p.bulk[lane], p.bulkStop[lane], p.bulkSeq[lane] = s, stop, p.bulkOpens
	}
	return p.bulk[lane], p.bulkOpens
}

// Close closes all streams in the pool.
func (p *StreamPool) Close() error {
	// End every wait on the pool's streams first. A request stuck on a friend that
	// stopped reading (a gRPC Send under flow control) holds its stream's lock, and
	// a stream's Close needs that lock. Cancelling takes no lock, so Close never
	// waits on the network, whatever lock its caller holds: Rename and the unmount
	// drain call it under OpenMapLock, which every FUSE call needs.
	if p.cancel != nil {
		p.cancel()
	}
	p.mu.Lock()
	p.closed = true
	bulk, stops := p.bulk, p.bulkStop
	p.bulk, p.bulkStop = [bulkLanes]types.RemoteFileStream{}, [bulkLanes]context.CancelFunc{}
	p.mu.Unlock()
	var firstErr error
	for i, s := range bulk {
		if s == nil {
			continue
		}
		stops[i]() // the lane's wait ends before its Close
		if err := s.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	for _, s := range p.streams {
		if err := s.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
