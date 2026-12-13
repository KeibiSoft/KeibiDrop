// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: Two writers on one Teleport file. After this side accepts the peer's
// ABOUTME: newer version, reads must serve that version: never a mix, never stale.

package filesystem

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
	"github.com/stretchr/testify/require"
	"github.com/zeebo/xxh3"
)

// versionedPeer serves the current version of one file, as a real peer does:
// reads and fills see the bytes at the time of the call, and GetChunkHashes
// hashes the current bytes per chunk.
type versionedPeer struct {
	mu      sync.Mutex
	content []byte
	fetched atomic.Int64 // bytes served by ReadAt
	spans   []string     // offset+len of each ReadAt, for a readable failure
}

func (p *versionedPeer) set(b []byte) {
	p.mu.Lock()
	p.content = append([]byte(nil), b...)
	p.mu.Unlock()
}

func (p *versionedPeer) current() []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.content
}

func (p *versionedPeer) OpenRemoteFile(_ context.Context, _ uint64, _ string) (types.RemoteFileStream, error) {
	return &versionedStream{p: p}, nil
}

func (p *versionedPeer) StreamFile(_ context.Context, _ string, start uint64) (types.StreamFileReceiver, error) {
	return &blockStreamReceiver{content: p.current(), offset: start}, nil
}

func (p *versionedPeer) GetChunkHashes(_ context.Context, _ string, chunkSize, from, count uint64) (types.ChunkHashReceiver, error) {
	b := p.current()
	pairs := make([]hashPair, 0, count)
	for c := from; c < from+count; c++ {
		begin := c * chunkSize
		if begin >= uint64(len(b)) {
			break
		}
		end := min(begin+chunkSize, uint64(len(b)))
		pairs = append(pairs, hashPair{idx: c, hash: xxh3.Hash(b[begin:end])})
	}
	return &hashReceiver{pairs: pairs}, nil
}

type versionedStream struct{ p *versionedPeer }

func (s *versionedStream) ReadAt(_ context.Context, offset, size int64) ([]byte, error) {
	b := s.p.current()
	if offset >= int64(len(b)) {
		return nil, nil
	}
	end := min(offset+size, int64(len(b)))
	s.p.fetched.Add(end - offset)
	s.p.mu.Lock()
	s.p.spans = append(s.p.spans, fmt.Sprintf("%d+%d", offset/int64(ChunkSize), (end-offset)/int64(ChunkSize)))
	s.p.mu.Unlock()
	return append([]byte(nil), b[offset:end]...), nil
}

func (s *versionedStream) Close() error { return nil }

// lookup is the kernel's Getattr before an open.
func lookup(t *testing.T, d *Dir, path string) {
	t.Helper()
	var st winfuse.Stat_t
	require.Equal(t, 0, d.Getattr(path, &st, ^uint64(0)))
}

// readThrough reads path whole through the FUSE surface, as an app does.
func readThrough(t *testing.T, d *Dir, path string) (data []byte, statSize int64) {
	t.Helper()
	lookup(t, d, path)
	fi := &winfuse.FileInfo_t{Flags: winfuse.O_RDONLY}
	require.Equal(t, 0, d.OpenEx(path, fi))
	defer d.Release(path, fi.Fh)
	var st winfuse.Stat_t
	require.Equal(t, 0, d.Getattr(path, &st, fi.Fh))
	buf := make([]byte, 1<<20)
	for off := int64(0); ; {
		n := d.Read(path, buf, off, fi.Fh)
		require.GreaterOrEqual(t, n, 0, "read at %d", off)
		if n == 0 {
			break
		}
		data = append(data, buf[:n]...)
		off += int64(n)
	}
	return data, st.Size
}

// writeThrough writes p at off through the FUSE surface and closes the file.
func writeThrough(t *testing.T, d *Dir, path string, p []byte, off int64) {
	t.Helper()
	lookup(t, d, path)
	fi := &winfuse.FileInfo_t{Flags: winfuse.O_RDWR}
	require.Equal(t, 0, d.OpenEx(path, fi))
	require.Equal(t, len(p), d.Write(path, p, off, fi.Fh))
	require.Equal(t, 0, d.Release(path, fi.Fh))
}

// changedChunks names the chunks where a and b differ, for a readable failure.
func changedChunks(a, b []byte) []int {
	var out []int
	cs := ChunkSize
	for c := 0; c*cs < max(len(a), len(b)); c++ {
		ab, ae := min(c*cs, len(a)), min((c+1)*cs, len(a))
		bb, be := min(c*cs, len(b)), min((c+1)*cs, len(b))
		if !bytes.Equal(a[ab:ae], b[bb:be]) {
			out = append(out, c)
		}
	}
	return out
}

// withChunk returns a copy of b with chunk c filled with fill.
func withChunk(b []byte, c int, fill byte) []byte {
	out := append([]byte(nil), b...)
	copy(out[c*ChunkSize:(c+1)*ChunkSize], bytes.Repeat([]byte{fill}, ChunkSize))
	return out
}

// Two writers without the network: this side writes one chunk of the peer's
// file, then accepts two newer peer versions with no base (the peer wins). Each
// read returns exactly the accepted version.
func TestTwoWriters_AcceptedVersionIsWhatReadsServe(t *testing.T) {
	const path = "/two.bin"
	size := int64(40 * ChunkSize) // 20 MiB: above reconcileMinSize, so the reconcile runs
	v0 := makePattern(int(size))
	peer := &versionedPeer{}
	peer.set(v0)

	d := newTestDir(t.TempDir())
	d.SetCtx(context.Background())
	d.SetOnLocalChange(func(types.FileEvent) {})
	d.SetStreamProvider(func() types.FileStreamProvider { return peer })

	t0 := time.Now()
	require.NoError(t, d.AddRemoteFileWithBase(nopLogger(), path, "two.bin", remoteStat(size, t0), 0))
	got, _ := readThrough(t, d, path)
	require.True(t, bytes.Equal(v0, got), "cold read: chunks %v differ", changedChunks(v0, got))

	// This side writes chunk 4; the peer never sees it.
	writeThrough(t, d, path, bytes.Repeat([]byte{'L'}, ChunkSize), 4*int64(ChunkSize))
	got, _ = readThrough(t, d, path)
	require.True(t, bytes.Equal(withChunk(v0, 4, 'L'), got), "after the local write: chunks %v differ",
		changedChunks(withChunk(v0, 4, 'L'), got))

	// The peer edits chunk 30 of its own copy and announces it, newer, no base.
	v1 := withChunk(v0, 30, 'P')
	peer.set(v1)
	require.NoError(t, d.AddRemoteFileWithBase(nopLogger(), path, "two.bin", remoteStat(size, t0.Add(10*time.Second)), 0))
	settleReconcile(t, d, path)
	got, n := readThrough(t, d, path)
	require.EqualValues(t, size, n)
	require.True(t, bytes.Equal(v1, got), "after the accepted in-place edit: chunks %v differ from the peer's version",
		changedChunks(v1, got))

	// The peer appends one chunk and announces it, newer, no base.
	v2 := append(append([]byte(nil), v1...), bytes.Repeat([]byte{'A'}, ChunkSize)...)
	peer.set(v2)
	require.NoError(t, d.AddRemoteFileWithBase(nopLogger(), path, "two.bin", remoteStat(int64(len(v2)), t0.Add(20*time.Second)), 0))
	settleReconcile(t, d, path)
	got, n = readThrough(t, d, path)
	require.EqualValues(t, len(v2), n, "stat size after the append")
	require.Equal(t, len(v2), len(got), "a read must return as many bytes as stat says")
	require.True(t, bytes.Equal(v2, got), "after the accepted append: chunks %v differ", changedChunks(v2, got))

	// A second read of the same version fetches nothing.
	before := peer.fetched.Load()
	peer.mu.Lock()
	peer.spans = nil
	peer.mu.Unlock()
	got, _ = readThrough(t, d, path)
	require.True(t, bytes.Equal(v2, got))
	peer.mu.Lock()
	spans := append([]string(nil), peer.spans...)
	peer.mu.Unlock()
	require.Zero(t, peer.fetched.Load()-before, "a second read must be served from the cache; it fetched chunk+count %v", spans)

	// A read past the end returns nothing and fetches nothing.
	lookup(t, d, path)
	fi := &winfuse.FileInfo_t{Flags: winfuse.O_RDONLY}
	require.Equal(t, 0, d.OpenEx(path, fi))
	before = peer.fetched.Load()
	require.Equal(t, 0, d.Read(path, make([]byte, ChunkSize), int64(len(v2))+int64(ChunkSize), fi.Fh))
	require.Equal(t, 0, d.Release(path, fi.Fh))
	require.Zero(t, peer.fetched.Load()-before, "a read past the end must not fetch")
}

// Turn-taking: the peer took this side's edit, then edited another block. The
// chunk this side rewrote holds the peer's bytes, so the reconcile proves it
// from disk and no read fetches it again.
func TestTwoWriters_TurnTakingFetchesOnlyThePeersChange(t *testing.T) {
	const path = "/turn.bin"
	size := int64(40 * ChunkSize) // blocks: chunks 0-31 and 32-39
	v0 := makePattern(int(size))
	peer := &versionedPeer{}
	peer.set(v0)

	d := newTestDir(t.TempDir())
	d.SetCtx(context.Background())
	d.SetOnLocalChange(func(types.FileEvent) {})
	d.SetStreamProvider(func() types.FileStreamProvider { return peer })

	t0 := time.Now()
	require.NoError(t, d.AddRemoteFileWithBase(nopLogger(), path, "turn.bin", remoteStat(size, t0), 0))
	readThrough(t, d, path)
	writeThrough(t, d, path, bytes.Repeat([]byte{'L'}, ChunkSize), 4*int64(ChunkSize)) // block 0
	d.AfmLock.RLock()
	f := d.AllFileMap[path]
	d.AfmLock.RUnlock()
	ours := localIdentity(f)

	// The peer holds our version, edits chunk 36 (block 1), and announces from
	// it.
	v1 := withChunk(withChunk(v0, 4, 'L'), 36, 'P')
	peer.set(v1)
	require.NoError(t, d.AddRemoteFileWithBase(nopLogger(), path, "turn.bin", remoteStat(size, t0.Add(10*time.Second)), ours))
	settleReconcile(t, d, path)
	peer.mu.Lock()
	peer.spans = nil
	peer.mu.Unlock()
	got, _ := readThrough(t, d, path)
	require.True(t, bytes.Equal(v1, got), "chunks %v differ from the peer's version", changedChunks(v1, got))
	peer.mu.Lock()
	spans := append([]string(nil), peer.spans...)
	peer.mu.Unlock()
	for _, s := range spans {
		var first, n int
		_, err := fmt.Sscanf(s, "%d+%d", &first, &n)
		require.NoError(t, err)
		require.GreaterOrEqual(t, first, 32, "block 0 holds no change of the peer, yet it was fetched: %v", spans)
	}
	require.NotEmpty(t, spans, "the peer's change in block 1 must be fetched")
}

// settleReconcile waits until the async reconcile of path has marked what it
// proves, so a read sees its result.
func settleReconcile(t *testing.T, d *Dir, path string) {
	t.Helper()
	testkit.Eventually(t, 2*time.Second, 10*time.Millisecond, func() bool {
		d.RemoteFilesLock.RLock()
		f := d.RemoteFiles[path]
		d.RemoteFilesLock.RUnlock()
		if f == nil {
			return false
		}
		f.metaMu.RLock()
		bm := f.Bitmap
		f.metaMu.RUnlock()
		return bm != nil && bm.Have() > 0
	}, "the reconcile to mark what it proves")
}
