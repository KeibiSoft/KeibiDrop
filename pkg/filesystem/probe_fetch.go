// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

//go:build !android

package filesystem

import (
	"errors"
	"log/slog"
	"os"

	"github.com/zeebo/xxh3"
)

// streamProvenLocked is the read-ahead gate; the caller holds f.raMu. A stream
// is proven once it has consumed half a block. A thumbnailer or a filmstrip
// probe reads a few hundred KiB per touch and never gets there. An earlier
// rule armed after 2 MiB of dense consumption; live on macFUSE (2026-09-09)
// the kernel's own look-ahead reads after one probe met it, and a filmstrip
// of twenty probes primed the window and pulled 95% of the clip anyway.
func streamProvenLocked(f *File) bool {
	return f.raStreamActive && f.raStreamBytes >= int64(ReadAheadBlock)/2
}

// fetchUnit is the on-demand fetch unit: ProbeFetch with read-ahead on, the
// whole block with it off (the block fetch is then the only batching left).
func (d *Dir) fetchUnit() int64 {
	if d.ReadAheadWindowBlocks <= 0 {
		return int64(ReadAheadBlock)
	}
	return int64(ProbeFetch)
}

// beginFetchSpan makes the caller the leader for the units of [start, end)
// that nobody owns yet and returns the range it owns, [from, owned). It skips
// leading units that already landed: a fetch marks the bitmap before it leaves
// inflight, so a read that checked the bitmap a moment earlier, or a read-ahead
// block whose first unit an on-demand read landed, would fetch them again. It
// stops before a unit another fetch owns or that already landed; the caller
// fetches [from, owned) and, when its request runs past that, waits for the
// other owner (see fetchAt). When the first missing unit is already owned the
// caller joins that fetch instead (leader false). When every unit landed the
// caller joins a fetch that has already finished, and reads the cache.
func (f *File) beginFetchSpan(start, end, unit int64, bm *ChunkBitmap) (bf *blockFetch, leader bool, from, owned int64) {
	return f.beginSpan(start, end, unit, bm, false)
}

// beginWindowSpan is beginFetchSpan for the read-ahead window: it also passes
// leading units another fetch owns, so a window in a reader's block takes the
// units after the reader's. With nothing left to own, leader is false.
func (f *File) beginWindowSpan(start, end, unit int64, bm *ChunkBitmap) (bf *blockFetch, leader bool, from, owned int64) {
	return f.beginSpan(start, end, unit, bm, true)
}

// beginSpan is beginFetchSpan and beginWindowSpan; passOwned selects the
// window's rule for leading units that another fetch owns.
func (f *File) beginSpan(start, end, unit int64, bm *ChunkBitmap, passOwned bool) (bf *blockFetch, leader bool, from, owned int64) {
	f.fetchMu.Lock()
	defer f.fetchMu.Unlock()
	if f.inflight == nil {
		f.inflight = make(map[int64]*blockFetch)
	}
	landed := func(u int64) bool { return bm != nil && bm.HasRange(u, int(min(unit, end-u))) }
	for start < end && (landed(start) || passOwned && f.inflight[start] != nil) {
		start += unit
	}
	if start >= end {
		bf = &blockFetch{done: make(chan struct{})}
		bf.settle(nil)
		return bf, false, end, end
	}
	if first := f.inflight[start]; first != nil {
		return first, false, start, start
	}
	bf = &blockFetch{done: make(chan struct{})}
	from, owned = start, start
	for u := start; u < end; u += unit {
		if f.inflight[u] != nil {
			break
		}
		if u > start && landed(u) {
			break
		}
		f.inflight[u] = bf
		bf.keys = append(bf.keys, u)
		owned = min(u+unit, end)
	}
	return bf, true, from, owned
}

// fetchAt returns the fetch that owns the unit at start, or nil.
func (f *File) fetchAt(start int64) *blockFetch {
	f.fetchMu.Lock()
	defer f.fetchMu.Unlock()
	return f.inflight[start]
}

// errCopyChanged: the friend's bytes came too late for the copy they were
// fetched for. A program here emptied or cut the file meanwhile, or the friend
// saved a newer version.
var errCopyChanged = errors.New("the copy changed while its bytes were on their way")

// markCached lands a fetched range of version bm in f's cache file chunk by
// chunk and marks every chunk fully inside it, with its fingerprint. A chunk
// already present is skipped: an on-demand read landed it, or a local write
// holds it (fillForWrite), and the peer's bytes must never go over the app's.
// Returns the bytes written. base is chunk-aligned (fetch bounds are multiples
// of ChunkSize); a partial tail chunk is written, never marked.
func (f *File) markCached(cacheFD *os.File, bm *ChunkBitmap, data []byte, base, remoteFileSize int64) (int, error) {
	if bm == nil {
		return f.landChunk(cacheFD, nil, 0, data, base, false)
	}
	cs := int64(ChunkSize)
	end := base + int64(len(data))
	written := 0
	for pos := base; pos < end; {
		c := int(pos / cs)
		chunkBegin := int64(c) * cs
		chunkEnd := min(chunkBegin+cs, end)
		if remoteFileSize > 0 && chunkEnd > remoteFileSize {
			chunkEnd = remoteFileSize
		}
		if chunkEnd <= pos {
			break
		}
		full := chunkEnd == chunkBegin+cs || (remoteFileSize > 0 && chunkEnd == remoteFileSize)
		n, err := f.landChunk(cacheFD, bm, c, data[pos-base:chunkEnd-base], pos, pos == chunkBegin && full)
		written += n
		if err != nil {
			return written, err
		}
		pos = chunkEnd
	}
	return written, nil
}

// landChunk writes one part of version bm, and marks chunk c when the part is
// the whole of it. Check and write share one read hold of metaMu: a local write
// claims the file under it before its bytes go to the disk, and a truncate or a
// newer version replaces the bitmap under it. Such a change shows here, or it
// comes after these bytes. Checked apart, an old answer went over a file that a
// program had just saved.
func (f *File) landChunk(cacheFD *os.File, bm *ChunkBitmap, c int, part []byte, at int64, whole bool) (int, error) {
	f.metaMu.RLock()
	defer f.metaMu.RUnlock()
	if f.Bitmap != bm || bm == nil && f.LocalNewer {
		return 0, errCopyChanged
	}
	if bm != nil && bm.Has(c) {
		return 0, nil
	}
	n, err := cacheFD.WriteAt(part, at)
	if err == nil && whole {
		bm.Set(c)
		bm.SetHash(c, xxh3.Hash(part))
	}
	return n, err
}

// closeCache closes the cache descriptor of f while no byte is on its way into it:
// landChunk writes under a read hold of metaMu. A Close that meets a write can wait
// for ever on Windows (Go 1.26, readWriteLock in internal/poll keeps a reference
// when the close comes between its two locks), and with the lock of all handles held,
// so did the whole folder.
func (f *File) closeCache(cacheFD *os.File) error {
	f.metaMu.Lock()
	defer f.metaMu.Unlock()
	return cacheFD.Close()
}

// preadCached serves a request from the cache file once its chunks are marked,
// clamped to the remote size (the pre-allocated file may hold bytes past it).
func (d *Dir) preadCached(logger *slog.Logger, fd int, buff []byte, offset, remoteFileSize int64) int {
	n, err := platPread(fd, buff, offset)
	if err != nil {
		logger.Error("Local pread failed after a fetch landed", "error", err)
		return int(convertOsErrToSyscallErrno("pread", err))
	}
	if remoteFileSize > 0 && offset+int64(n) > remoteFileSize {
		n = int(remoteFileSize - offset)
		if n < 0 {
			n = 0
		}
	}
	return n
}

// beginBlockFetch registers one key: the sibling warmer's whole small file
// lives in unit 0. Kept as the single-key form of beginFetchSpan.
func (f *File) beginBlockFetch(start int64) (bf *blockFetch, leader bool) {
	f.fetchMu.Lock()
	defer f.fetchMu.Unlock()
	if f.inflight == nil {
		f.inflight = make(map[int64]*blockFetch)
	}
	if bf = f.inflight[start]; bf != nil {
		return bf, false
	}
	bf = &blockFetch{done: make(chan struct{}), keys: []int64{start}}
	f.inflight[start] = bf
	return bf, true
}

// finishBlockFetch is finishFetch for a fetch registered under one key.
func (f *File) finishBlockFetch(start int64, bf *blockFetch, err error) {
	if len(bf.keys) == 0 {
		bf.keys = []int64{start}
	}
	f.finishFetch(bf, err)
}
