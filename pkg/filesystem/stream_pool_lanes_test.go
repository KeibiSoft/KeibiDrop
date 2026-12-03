// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: A window lane whose stream died is dropped and opened again, so
// ABOUTME: read-ahead goes on through a lane outage instead of failing on it.

package filesystem

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/pkg/types"
)

// deadLaneProvider serves content on the miss lane. Its first window lane is
// the dead stream of a connection that went away; later ones work.
type deadLaneProvider struct {
	content   []byte
	bulkOpens atomic.Int64
}

func (p *deadLaneProvider) OpenRemoteFile(context.Context, uint64, string) (types.RemoteFileStream, error) {
	return &countingStream{p: &countingProvider{content: p.content}}, nil
}

func (p *deadLaneProvider) StreamFile(context.Context, string, uint64) (types.StreamFileReceiver, error) {
	return nil, errors.New("not used")
}

func (p *deadLaneProvider) OpenRemoteFileBulk(context.Context, uint64, string) (types.RemoteFileStream, error) {
	if p.bulkOpens.Add(1) == 1 {
		return deadStream{}, nil
	}
	return &countingStream{p: &countingProvider{content: p.content}}, nil
}

// One failed window fetch on a dead lane; the next fetch opens the lane again
// and lands its bytes. Before, the pool kept the dead stream for good.
func TestStreamPool_DeadWindowLaneIsOpenedAgain(t *testing.T) {
	content := makePattern(2 * int(ReadAheadBlock))
	prov := &deadLaneProvider{content: content}
	pool, err := NewStreamPool(prov, context.Background(), 1, "/f.bin", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	const size = 256 * 1024
	if _, err := pool.ReadAtBulk(context.Background(), 0, size); err == nil {
		t.Fatal("the dead lane served a fetch")
	}
	got, err := pool.ReadAtBulk(context.Background(), 0, size)
	if err != nil {
		t.Fatalf("the window fetch after a dead lane failed: %v", err)
	}
	if !bytes.Equal(got, content[:size]) {
		t.Fatal("the reopened lane served wrong bytes")
	}
	if n := prov.bulkOpens.Load(); n != 2 {
		t.Fatalf("window lane opens = %d, want 2", n)
	}
}

// outageProvider's window lanes are dead while down is set, as during a link
// outage; the miss lane works throughout.
type outageProvider struct {
	content []byte
	down    atomic.Bool
}

func (p *outageProvider) OpenRemoteFile(context.Context, uint64, string) (types.RemoteFileStream, error) {
	return &countingStream{p: &countingProvider{content: p.content}}, nil
}

func (p *outageProvider) StreamFile(context.Context, string, uint64) (types.StreamFileReceiver, error) {
	return nil, errors.New("not used")
}

func (p *outageProvider) OpenRemoteFileBulk(context.Context, uint64, string) (types.RemoteFileStream, error) {
	if p.down.Load() {
		return deadStream{}, nil
	}
	return &countingStream{p: &countingProvider{content: p.content}}, nil
}

// A failed window pulls the frontier back to its first missing block and holds
// refills a moment; the next refill lands that block. Before, the frontier
// stayed past blocks that never came, and reads crawled on demand.
func TestReadAhead_FailedWindowPullsTheFrontierBack(t *testing.T) {
	content := makePattern(4 * int(ReadAheadBlock))
	prov := &outageProvider{content: content}
	prov.down.Store(true)
	root, fh, cleanup := newReadAheadFileWith(t, int64(len(content)), prov)
	defer cleanup()
	f := root.OpenFileHandlers[fh].File
	pool, err := NewStreamPool(prov, context.Background(), fh, "/f.bin", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	f.StreamPool = pool
	size := int64(len(content))

	f.raPrefetchedTo = 3 // what maybeReadAhead sets before the range runs
	f.CacheWg.Add(1)
	root.prefetchRange(f, pool, f.CacheFD, f.Bitmap, 1, 3, size, context.Background())
	if f.raPrefetchedTo != 1 {
		t.Fatalf("frontier after the failed window = block %d, want 1", f.raPrefetchedTo)
	}
	if f.raHoldUntil <= time.Now().UnixNano() {
		t.Fatal("no hold after the failed window")
	}

	prov.down.Store(false) // the link is back
	f.CacheWg.Add(1)
	root.prefetchRange(f, pool, f.CacheFD, f.Bitmap, 1, 3, size, context.Background())
	if !f.Bitmap.HasRange(ReadAheadBlock, int(ReadAheadBlock)) {
		t.Fatal("the refill after the hold did not land the block")
	}
}

// After the session's lanes change (a reconnect, a QUIC lane back up), the
// next read moves the file to a pool on the session's current provider. The
// old pool stays open, so the reads still in it finish.
func TestRead_PoolFollowsTheLanes(t *testing.T) {
	content := makePattern(2 * int(ReadAheadBlock)) // two fetch units: each read below misses
	before := &countingProvider{content: content}
	after := &countingProvider{content: content}
	root, fh, cleanup := newReadAheadFileWith(t, int64(len(content)), before)
	defer cleanup()
	f := root.OpenFileHandlers[fh].File
	old, err := NewStreamPool(before, context.Background(), fh, "/f.bin", 1)
	if err != nil {
		t.Fatal(err)
	}
	f.StreamPool = old
	var lanes atomic.Uint64
	root.SetLaneGen(&lanes)
	root.SetStreamProvider(func() types.FileStreamProvider { return after })

	buf := make([]byte, 128*1024)
	if n := root.Read("/f.bin", buf, 0, fh); n != len(buf) {
		t.Fatalf("read before the change returned %d", n)
	}
	if before.reads.Load() == 0 || after.reads.Load() != 0 {
		t.Fatalf("before the change: %d fetches on the old lanes, %d on the new", before.reads.Load(), after.reads.Load())
	}

	lanes.Add(1)
	if n := root.Read("/f.bin", buf, ReadAheadBlock, fh); n != len(buf) {
		t.Fatalf("read after the change returned %d", n)
	}
	if after.reads.Load() == 0 {
		t.Fatal("the read after the lane change fetched on the old pool")
	}
	if f.StreamPool == old {
		t.Fatal("the file still holds the old pool")
	}
	old.mu.Lock()
	closed := old.closed
	old.mu.Unlock()
	if closed {
		t.Fatal("the old pool closed at once, under reads that may still use it")
	}
}

// After a failed window, the refill takes the rest of the reader's own block,
// as a first window does. Before, it started past the head, and the reader
// crawled through its block one probe and one round trip at a time.
func TestReadAhead_RefillAfterAFailureTakesTheHeadsBlock(t *testing.T) {
	content := makePattern(4 * int(ReadAheadBlock))
	prov := &outageProvider{content: content}
	prov.down.Store(true)
	root, fh, cleanup := newReadAheadFileWith(t, int64(len(content)), prov)
	defer cleanup()
	root.ReadAheadWindowBlocks = 2
	f := root.OpenFileHandlers[fh].File
	pool, err := NewStreamPool(prov, context.Background(), fh, "/f.bin", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	f.StreamPool = pool
	size, ra := int64(len(content)), int64(ReadAheadBlock)
	head := ra + int64(ProbeFetch) // the reader is one unit into block 1
	for c := 0; c < int(head/ChunkSize); c++ {
		f.Bitmap.Set(c)
	}
	f.raStreamActive, f.raStreamBytes, f.raHeadOffset = true, head, head
	f.raPrimed = true
	f.raPrefetchedTo = 3 // what maybeReadAhead sets before the range runs

	f.CacheWg.Add(1)
	root.prefetchRange(f, pool, f.CacheFD, f.Bitmap, 2, 3, size, context.Background())
	prov.down.Store(false) // the link is back
	f.raHoldUntil = 0      // and the hold has passed
	root.maybeReadAhead(f, pool, f.CacheFD, f.Bitmap, head, 128*1024, size)
	f.CacheWg.Wait()
	if !f.Bitmap.HasRange(head, int(2*ra-head)) {
		t.Fatal("the refill after a failed window left the rest of the head's block to the reader")
	}
}

// connProvider opens window lanes on its current connection; a lane dies with
// the connection it opened on, as gRPC streams die with their transport.
type connProvider struct {
	content   []byte
	conn      atomic.Pointer[atomic.Bool] // true while the current connection lives
	bulkOpens atomic.Int64
	hold      chan struct{} // when set, a fetch says so on started, then waits on it
	started   chan struct{}
}

func newConnProvider(content []byte) *connProvider {
	p := &connProvider{content: content}
	p.conn.Store(new(atomic.Bool))
	p.conn.Load().Store(true)
	return p
}

// reconnect kills the current connection and makes a new one for later opens.
func (p *connProvider) reconnect() {
	p.conn.Load().Store(false)
	next := new(atomic.Bool)
	next.Store(true)
	p.conn.Store(next)
}

func (p *connProvider) OpenRemoteFile(context.Context, uint64, string) (types.RemoteFileStream, error) {
	return &countingStream{p: &countingProvider{content: p.content}}, nil
}

func (p *connProvider) StreamFile(context.Context, string, uint64) (types.StreamFileReceiver, error) {
	return nil, errors.New("not used")
}

func (p *connProvider) OpenRemoteFileBulk(context.Context, uint64, string) (types.RemoteFileStream, error) {
	p.bulkOpens.Add(1)
	return &connStream{p: p, alive: p.conn.Load()}, nil
}

type connStream struct {
	p      *connProvider
	alive  *atomic.Bool
	closed atomic.Bool
}

func (s *connStream) ReadAt(_ context.Context, offset, size int64) ([]byte, error) {
	if h := s.p.hold; h != nil {
		s.p.started <- struct{}{}
		<-h
	}
	if !s.alive.Load() {
		return nil, errors.New("the connection died")
	}
	return s.p.content[offset : offset+size], nil
}

func (s *connStream) Close() error { s.closed.Store(true); return nil }

// One failed window fetch drops every lane opened before it: they ride the
// same connection, so the other one is dead too. Before, only the failed lane
// went, and the next fetch failed again on the other one, at a hold each time.
func TestStreamPool_FailedFetchDropsEveryLane(t *testing.T) {
	content := makePattern(2 * int(ReadAheadBlock))
	prov := newConnProvider(content)
	pool, err := NewStreamPool(prov, context.Background(), 1, "/f.bin", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	ctx, ra := context.Background(), int64(ReadAheadBlock)
	const size = 256 * 1024
	for _, off := range []int64{0, ra} { // one fetch per lane
		if _, err := pool.ReadAtBulk(ctx, off, size); err != nil {
			t.Fatal(err)
		}
	}
	prov.reconnect()
	if _, err := pool.ReadAtBulk(ctx, 0, size); err == nil {
		t.Fatal("a lane on the dead connection served a fetch")
	}
	if !pool.bulkFailed.Load() {
		t.Fatal("a failed window fetch did not mark the pool: its new lanes ride the fallback")
	}
	got, err := pool.ReadAtBulk(ctx, ra, size)
	if err != nil {
		t.Fatalf("the other lane still rode the dead connection: %v", err)
	}
	if !bytes.Equal(got, content[ra:ra+size]) {
		t.Fatal("the reopened lane served wrong bytes")
	}
	if n := prov.bulkOpens.Load(); n != 3 {
		t.Fatalf("window lane opens = %d, want 3", n)
	}
}

// A lane opened while the failed fetch was in flight stays: it is not on the
// connection that failed, and a fetch may be using it.
func TestStreamPool_LaneOpenedAfterTheFailedFetchStays(t *testing.T) {
	content := makePattern(2 * int(ReadAheadBlock))
	prov := newConnProvider(content)
	pool, err := NewStreamPool(prov, context.Background(), 1, "/f.bin", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	ctx, ra := context.Background(), int64(ReadAheadBlock)
	const size = 256 * 1024
	if _, err := pool.ReadAtBulk(ctx, 0, size); err != nil { // lane 0 opens
		t.Fatal(err)
	}
	hold := make(chan struct{})
	prov.hold, prov.started = hold, make(chan struct{})
	failed := make(chan error, 1)
	go func() {
		_, err := pool.ReadAtBulk(ctx, 0, size) // starts on lane 0, held
		failed <- err
	}()
	<-prov.started // the fetch is in flight
	prov.hold = nil
	prov.reconnect()
	if _, err := pool.ReadAtBulk(ctx, ra, size); err != nil { // lane 1 opens on the new connection
		t.Fatal(err)
	}
	pool.mu.Lock()
	fresh := pool.bulk[1].(*connStream)
	pool.mu.Unlock()
	close(hold)
	if err := <-failed; err == nil {
		t.Fatal("the held fetch on the dead connection succeeded")
	}
	if fresh.closed.Load() {
		t.Fatal("the failure closed a lane opened after its fetch began")
	}
	if _, err := pool.ReadAtBulk(ctx, ra, size); err != nil || prov.bulkOpens.Load() != 2 {
		t.Fatalf("lane 1 after the failure: err %v, opens %d, want nil and 2", err, prov.bulkOpens.Load())
	}
}

// laneChangeProvider serves content; its first window fetch changes the
// session's lanes, as a reconnect that lands during the fetch does.
type laneChangeProvider struct {
	content []byte
	lanes   *atomic.Uint64
	changed atomic.Bool
	fetches atomic.Int64
}

func (p *laneChangeProvider) OpenRemoteFile(context.Context, uint64, string) (types.RemoteFileStream, error) {
	return &countingStream{p: &countingProvider{content: p.content}}, nil
}

func (p *laneChangeProvider) StreamFile(context.Context, string, uint64) (types.StreamFileReceiver, error) {
	return nil, errors.New("not used")
}

func (p *laneChangeProvider) OpenRemoteFileBulk(context.Context, uint64, string) (types.RemoteFileStream, error) {
	return laneChangeStream{p}, nil
}

type laneChangeStream struct{ p *laneChangeProvider }

func (s laneChangeStream) ReadAt(_ context.Context, offset, size int64) ([]byte, error) {
	s.p.fetches.Add(1)
	if s.p.changed.CompareAndSwap(false, true) {
		s.p.lanes.Add(1)
	}
	return s.p.content[offset : offset+size], nil
}

func (laneChangeStream) Close() error { return nil }

// A range in flight when the lanes change stops after the spans it issued and
// pulls the frontier back with no hold. Before, it went on with its pool, whose
// window lanes had fallen back to QUIC: 2 to 5 MB/s after the reconnect.
func TestReadAhead_RangeLeavesLanesThatChanged(t *testing.T) {
	content := makePattern(4 * int(ReadAheadBlock))
	var lanes atomic.Uint64
	prov := &laneChangeProvider{content: content, lanes: &lanes}
	root, fh, cleanup := newReadAheadFileWith(t, int64(len(content)), prov)
	defer cleanup()
	root.ReadAheadWindowBlocks = 2
	root.SetLaneGen(&lanes)
	f := root.OpenFileHandlers[fh].File
	pool, err := NewStreamPool(prov, context.Background(), fh, "/f.bin", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	f.StreamPool = pool
	size, ra := int64(len(content)), int64(ReadAheadBlock)
	f.raHeadOffset = ra  // the reader starts block 1: its span lands before the next is issued
	f.raPrefetchedTo = 4 // what maybeReadAhead sets before the range runs
	f.raPrimed = true

	f.CacheWg.Add(1)
	root.prefetchRange(f, pool, f.CacheFD, f.Bitmap, 1, 4, size, context.Background())
	if !f.Bitmap.HasRange(ra, int(ra)) {
		t.Fatal("the span issued before the lane change did not land")
	}
	if n := prov.fetches.Load(); n != 1 {
		t.Fatalf("window fetches on the old lanes = %d, want 1", n)
	}
	if f.raPrefetchedTo != 2 {
		t.Fatalf("frontier = block %d, want 2: the next refill fetches the rest", f.raPrefetchedTo)
	}
	if f.raHoldUntil != 0 {
		t.Fatal("a lane change set a hold: the next refill would wait for nothing")
	}
}

// slowLaneProvider's window lanes are a slow lane: a fetch waits until its
// stream ends, or until release closes. The miss lane serves content.
type slowLaneProvider struct {
	content []byte
	started chan struct{} // a window fetch began
	release chan struct{} // closed: window fetches answer
}

func (p *slowLaneProvider) OpenRemoteFile(context.Context, uint64, string) (types.RemoteFileStream, error) {
	return &countingStream{p: &countingProvider{content: p.content}}, nil
}

func (p *slowLaneProvider) StreamFile(context.Context, string, uint64) (types.StreamFileReceiver, error) {
	return nil, errors.New("not used")
}

func (p *slowLaneProvider) OpenRemoteFileBulk(ctx context.Context, _ uint64, _ string) (types.RemoteFileStream, error) {
	return &slowLaneStream{ctx: ctx, p: p}, nil
}

type slowLaneStream struct {
	ctx context.Context
	p   *slowLaneProvider
}

func (s *slowLaneStream) ReadAt(_ context.Context, offset, size int64) ([]byte, error) {
	s.p.started <- struct{}{}
	select {
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	case <-s.p.release:
		return s.p.content[offset : offset+size], nil
	}
}

func (s *slowLaneStream) Close() error { return nil }

// Leaving the window lanes ends the fetch in flight on them at once.
func TestStreamPool_LeaveBulkEndsAFetchInFlight(t *testing.T) {
	prov := &slowLaneProvider{content: makePattern(int(ReadAheadBlock)), started: make(chan struct{}, 1), release: make(chan struct{})}
	pool, err := NewStreamPool(prov, context.Background(), 1, "/f.bin", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	done := make(chan error, 1)
	go func() {
		_, err := pool.ReadAtBulk(context.Background(), 0, 256*1024)
		done <- err
	}()
	<-prov.started
	pool.leaveBulk()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("the fetch on a lane that was left succeeded")
		}
	case <-time.After(3 * time.Second):
		close(prov.release)
		t.Fatal("leaving the lanes did not end the fetch in flight")
	}
}

// slowSpanRange runs a window range on a pool of slowLaneProvider, with the
// span of block 1 in flight when it returns.
func slowSpanRange(t *testing.T, bulkFailed bool) (root *Dir, f *File, lanes *atomic.Uint64, prov *slowLaneProvider, rangeDone chan struct{}) {
	t.Helper()
	content := makePattern(4 * int(ReadAheadBlock))
	prov = &slowLaneProvider{content: content, started: make(chan struct{}, 4), release: make(chan struct{})}
	root, fh, cleanup := newReadAheadFileWith(t, int64(len(content)), prov)
	t.Cleanup(cleanup)
	root.ReadAheadWindowBlocks = 2
	lanes = new(atomic.Uint64)
	root.SetLaneGen(lanes)
	f = root.OpenFileHandlers[fh].File
	ctx, stop := context.WithCancel(context.Background())
	pool, err := NewStreamPool(prov, ctx, fh, "/f.bin", 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stop(); _ = pool.Close() })
	pool.bulkFailed.Store(bulkFailed)
	f.StreamPool = pool
	ra := int64(ReadAheadBlock)
	f.raHeadOffset = ra
	f.raPrefetchedTo = 3
	f.raPrimed = true
	rangeDone = make(chan struct{})
	f.CacheWg.Add(1)
	go func() {
		root.prefetchRange(f, pool, f.CacheFD, f.Bitmap, 1, 3, int64(len(content)), context.Background())
		close(rangeDone)
	}()
	<-prov.started // the span of block 1 is in flight
	return root, f, lanes, prov, rangeDone
}

// A span in flight on a window lane that fell back after a failure is left
// when the lanes change: a reconnect brought the TCP lane back. Before, the
// reader waited on it at QUIC speed, 7 s for one block on the real link.
func TestReadAhead_SpanOnAFallbackLaneIsLeftWhenTheLanesChange(t *testing.T) {
	_, f, lanes, prov, rangeDone := slowSpanRange(t, true)
	lanes.Add(1) // the reconnect
	select {
	case <-rangeDone:
	case <-time.After(3 * time.Second):
		close(prov.release)
		t.Fatal("the span on the fallback lane was not left")
	}
	if f.raPrefetchedTo != 1 {
		t.Fatalf("frontier = block %d, want 1: the next refill fetches the span again", f.raPrefetchedTo)
	}
	if f.raHoldUntil != 0 {
		t.Fatal("leaving a lane set a hold")
	}
}

// A span on window lanes that never failed is kept through a lane change (the
// QUIC lane coming up at the start of a session); only the next is not issued.
func TestReadAhead_HealthySpanIsKeptWhenTheLanesChange(t *testing.T) {
	_, f, lanes, prov, rangeDone := slowSpanRange(t, false)
	lanes.Add(1)
	select {
	case <-rangeDone:
		t.Fatal("a healthy span was left at a lane change")
	case <-time.After(3 * laneCheckEvery):
	}
	close(prov.release)
	<-rangeDone
	ra := int64(ReadAheadBlock)
	if !f.Bitmap.HasRange(ra, int(ra)) {
		t.Fatal("the kept span did not land")
	}
	if f.raPrefetchedTo != 2 {
		t.Fatalf("frontier = block %d, want 2", f.raPrefetchedTo)
	}
}
