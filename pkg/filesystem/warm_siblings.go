//go:build !android

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: Background sibling warmer. A cold read of a small file batches its
// ABOUTME: announced small siblings into one ReadBatch request and caches them.

package filesystem

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/KeibiSoft/KeibiDrop/pkg/types"
	"github.com/zeebo/xxh3"
)

// warmBatchTimeout bounds one warm batch. Waiters on claimed files block until
// their claim settles, so a hung batch must time out, never hang FUSE reads.
const warmBatchTimeout = 60 * time.Second

// warmFailCooldown delays the next warm attempt for a directory after a
// failed batch, so a broken link does not retrigger on every read.
const warmFailCooldown = 5 * time.Second

// WarmHeadMinRTT is the round trip from which a walk's warm batch also takes
// the heads of the folder's bigger files. Heads are off unless
// KEIBIDROP_WARM_HEADS=1: they slowed a cold walk at a 190 ms round trip.
const WarmHeadMinRTT = 15 * time.Millisecond

// warmHeadRate is the link rate the head budget assumes when it turns a round
// trip into bytes: a good WAN path.
const warmHeadRate = 32 << 20 // bytes per second

// WarmHeadMaxBudget caps one batch with heads: past it the bytes for files
// nobody opens cost more than the round trips they save.
const WarmHeadMaxBudget = 32 << 20

// warmWalkWindow: a second cold first read in the same directory within this
// long is a walk of that directory (tar, grep -r, a copy). A lone cold open,
// as in random access, warms only the small files, as before.
const warmWalkWindow = 3 * time.Second

// warmPlan is the head size and batch budget for a walk at rtt. Below
// WarmHeadMinRTT: no heads. From it: one-unit heads, twice the bandwidth-delay
// product, within WarmBatchBudget and WarmHeadMaxBudget.
func warmPlan(rtt time.Duration, unit int64) (head, budget int64) {
	if rtt < WarmHeadMinRTT || unit <= 0 || unit > ProbeFetch {
		return 0, WarmBatchBudget
	}
	bdp := int64(float64(warmHeadRate) * rtt.Seconds())
	return unit, min(max(2*bdp, int64(WarmBatchBudget)), int64(WarmHeadMaxBudget))
}

// warmClaim is one file claimed for a warm batch.
type warmClaim struct {
	path     string
	f        *File
	bf       *blockFetch
	bm       *ChunkBitmap // Bitmap snapshot at claim time. A swap mid-warm voids the claim.
	size     int64
	need     int64  // Bytes from offset 0 this claim lands: the file, or its head.
	buf      []byte // The head as its frames arrive.
	lf       *os.File
	openPath string
	done     bool
}

// finish settles the claim. err nil marks success; the claim's writer handle,
// if open, is always balanced with endDiskWriter.
func (c *warmClaim) finish(d *Dir, err error) {
	if c.done {
		return
	}
	c.done = true
	if c.lf != nil {
		_ = c.lf.Close()
		finalPath := c.openPath
		if err == nil && c.bm.IsComplete() {
			// The file may have been renamed while landing (git .lock dance).
			d.RemoteFilesLock.RLock()
			currentDiskPath := c.f.RealPathOfFile
			d.RemoteFilesLock.RUnlock()
			if currentDiskPath != c.openPath {
				if mkErr := os.MkdirAll(filepath.Dir(currentDiskPath), 0o755); mkErr == nil {
					if rnErr := os.Rename(c.openPath, currentDiskPath); rnErr == nil {
						finalPath = currentDiskPath
					}
				}
			}
		}
		c.f.endDiskWriter(d, finalPath)
	}
	c.f.finishBlockFetch(0, c.bf, err)
}

// maybeWarmSiblings is maybeWarmDir for a cold read of a small file.
func (d *Dir) maybeWarmSiblings(path string) {
	d.maybeWarmDir(path, 0)
}

// maybeWarmDir starts a warm batch for the folder of a cold first read, one per
// folder at a time. A small file warms its small siblings; with heads on, a
// second cold read there within warmWalkWindow warms the heads too.
func (d *Dir) maybeWarmDir(path string, size int64) {
	r := d.Root
	if r == nil {
		r = d
	}
	if r.warmDisabled || r.batchUnsupported.Load() {
		return
	}
	idx := strings.LastIndex(path, "/")
	if idx < 0 {
		return
	}
	dirPath := path[:idx]
	if dirPath == "" {
		dirPath = "/"
	}
	head, budget := int64(0), int64(WarmBatchBudget)
	if r.warmHeadsOn {
		head, budget = warmPlan(d.LinkRTT(), d.fetchUnit())
	}
	now := time.Now()
	r.warmMu.Lock()
	walk := r.lastColdDir == dirPath && now.Sub(r.lastColdAt) < warmWalkWindow
	r.lastColdDir, r.lastColdAt = dirPath, now
	if !walk {
		head, budget = 0, WarmBatchBudget
	}
	if size > SmallFileWarmThreshold && head == 0 {
		r.warmMu.Unlock()
		return // A bigger file alone warms nothing.
	}
	if r.warmDirs == nil {
		r.warmDirs = make(map[string]time.Time)
	}
	next, exists := r.warmDirs[dirPath]
	if exists && (next.IsZero() || now.Before(next)) {
		r.warmMu.Unlock()
		return
	}
	r.warmDirs[dirPath] = time.Time{} // In flight.
	r.warmMu.Unlock()
	go d.warmSiblings(dirPath, path, head, budget)
}

// collectWarmCandidates lists the announced, uncached, unedited small files of
// dirPath, and with head > 0 the bigger files whose first head bytes are not
// here, in name order rotated to start after the trigger file, bounded by
// budget and the server's path cap.
func (d *Dir) collectWarmCandidates(dirPath, triggerPath string, head, budgetCap int64) []*warmClaim {
	r := d.Root
	if r == nil {
		r = d
	}
	prefix := dirPath
	if prefix != "/" {
		prefix += "/"
	}

	type cand struct {
		path string
		f    *File
	}
	var cands []cand
	r.RemoteFilesLock.RLock()
	for k, f := range r.RemoteFiles {
		if k == triggerPath || !strings.HasPrefix(k, prefix) {
			continue
		}
		if strings.Contains(k[len(prefix):], "/") {
			continue // Not a direct child.
		}
		cands = append(cands, cand{path: k, f: f})
	}
	r.RemoteFilesLock.RUnlock()

	sort.Slice(cands, func(i, j int) bool { return cands[i].path < cands[j].path })
	// Rotate so the extraction frontier (the names after the trigger) warms first.
	start := sort.Search(len(cands), func(i int) bool { return cands[i].path > triggerPath })
	rotated := make([]cand, 0, len(cands))
	rotated = append(rotated, cands[start:]...)
	rotated = append(rotated, cands[:start]...)

	var claims []*warmClaim
	var budget int64
	for _, c := range rotated {
		if len(claims) >= WarmBatchMaxFiles || budget >= budgetCap {
			break
		}
		c.f.metaMu.RLock()
		bm := c.f.Bitmap
		notSynced := c.f.NotLocalSynced
		edited := c.f.LocalNewer || c.f.HadEdits
		gone := c.f.PeerStoppedSharing.Load() || c.f.localGone
		c.f.metaMu.RUnlock()
		if bm == nil || !notSynced || edited || gone {
			continue
		}
		size := bm.FileSize()
		if size <= 0 || bm.IsComplete() {
			continue
		}
		need := size
		if size > SmallFileWarmThreshold {
			// A head: the first fetch unit, the one a cold first read claims.
			if head <= 0 {
				continue
			}
			need = min(size, head)
			if bm.HasRange(0, int(need)) {
				continue
			}
		}
		bf, leader := c.f.beginBlockFetch(0)
		if !leader {
			continue // A reader or another warm owns it.
		}
		c.f.Download.Reset(uint64(size))
		claims = append(claims, &warmClaim{path: c.path, f: c.f, bf: bf, bm: bm, size: size, need: need})
		budget += need
	}
	return claims
}

// warmSiblings runs one warm batch for dirPath, up to budget bytes. Every claim
// settles on every exit path, or the FUSE readers waiting on it hang.
func (d *Dir) warmSiblings(dirPath, triggerPath string, head, budget int64) {
	r := d.Root
	if r == nil {
		r = d
	}
	ok := false
	defer func() {
		r.warmMu.Lock()
		if ok {
			delete(r.warmDirs, dirPath)
		} else {
			r.warmDirs[dirPath] = time.Now().Add(warmFailCooldown)
		}
		r.warmMu.Unlock()
	}()

	ctx := d.Ctx()
	// One prefetch-semaphore slot: warm batches and prefetches share the same
	// concurrency bound on the wire.
	select {
	case r.PrefetchSem <- struct{}{}:
		defer func() { <-r.PrefetchSem }()
	case <-ctx.Done():
		return
	}

	claims := d.collectWarmCandidates(dirPath, triggerPath, head, budget)
	if len(claims) == 0 {
		ok = true // Nothing to warm. The next cold miss rescans.
		return
	}
	// Claims are settled on every exit: a batch failure, a timeout, or a
	// panic must release waiting readers to their own fetch.
	defer func() {
		for _, c := range claims {
			c.finish(d, errBlockFetchIncomplete)
		}
	}()

	if !d.fetchAllowed() {
		return // Under the floor nothing is warmed; each reader meets the guard itself.
	}
	provider := d.OpenStreamProvider()
	br, hasBatch := provider.(types.BatchReader)
	if provider == nil || !hasBatch {
		// A provider without ReadBatch (test fake, teardown) behaves like an
		// old peer: stop warming for this session.
		r.batchUnsupported.Store(true)
		return
	}

	paths := make([]string, len(claims))
	claimByPath := make(map[string]*warmClaim, len(claims))
	for i, c := range claims {
		paths[i] = c.path
		claimByPath[c.path] = c
	}

	bctx, cancel := context.WithTimeout(ctx, warmBatchTimeout)
	defer cancel()
	var recv types.BatchFrameReceiver
	var err error
	if hr, ok := provider.(types.BatchHeadReader); ok && head > 0 {
		recv, err = hr.ReadBatchHeads(bctx, paths, uint64(budget), uint64(head))
	} else {
		recv, err = br.ReadBatch(bctx, paths, uint64(budget))
	}
	if err != nil {
		if errors.Is(err, types.ErrBatchUnsupported) {
			r.batchUnsupported.Store(true)
		}
		return
	}
	r.warmBatches.Add(1)

	for {
		frame, recvErr := recv.Recv()
		if recvErr != nil {
			if errors.Is(recvErr, types.ErrBatchUnsupported) {
				r.batchUnsupported.Store(true)
			}
			// io.EOF is the normal end. Claims the budget cut off settle via
			// the deferred backstop and self-fetch on their next read.
			ok = errors.Is(recvErr, io.EOF)
			return
		}
		c := claimByPath[frame.Path]
		if c == nil || c.done {
			continue
		}
		if frame.ErrCode != 0 || int64(frame.TotalSize) != c.size {
			// A size that moved means the origin's view of the file drifted:
			// skip it, the per-file path recovers.
			c.finish(d, errBlockFetchIncomplete)
			continue
		}
		// A small file arrives as one frame. A head comes in frames, in
		// order; a peer that predates heads sends the whole file, and the
		// claim keeps its first need bytes. A gap is drift, as above.
		if off := int64(frame.Offset); off != int64(len(c.buf)) {
			c.finish(d, errBlockFetchIncomplete)
			continue
		}
		data := frame.Data
		if len(c.buf) == 0 && int64(len(data)) >= c.need {
			d.landWarmFile(c, data[:c.need])
			continue
		}
		take := min(int64(len(data)), c.need-int64(len(c.buf)))
		c.buf = append(c.buf, data[:take]...)
		if int64(len(c.buf)) >= c.need {
			d.landWarmFile(c, c.buf)
			c.buf = nil
		} else if frame.FileDone {
			c.finish(d, errBlockFetchIncomplete) // The file ended short of the claim.
		}
	}
}

// landWarmFile writes one warmed file to its cache path with the same
// discipline as prefetch: pre-allocate, write before bitmap marks, mark and
// hash only fully covered chunks, register with the preserve_metadata
// arbiter, and re-verify the bitmap pointer around every step so an announce
// that swapped the bitmap mid-warm voids the claim instead of landing stale
// bytes as current.
func (d *Dir) landWarmFile(c *warmClaim, data []byte) {
	r := d.Root
	if r == nil {
		r = d
	}
	// The claim must still be the object at its path: a peer remove, a local
	// unlink or a rename over it replaced it.
	d.RemoteFilesLock.RLock()
	realPath := c.f.RealPathOfFile
	mapped := d.RemoteFiles[c.path] == c.f
	d.RemoteFilesLock.RUnlock()
	d.AfmLock.RLock()
	if af, ok := d.AllFileMap[c.path]; ok && af != c.f {
		mapped = false
	}
	d.AfmLock.RUnlock()
	if realPath == "" || !mapped {
		c.finish(d, errBlockFetchIncomplete)
		return
	}

	// Check and write under one read hold. Write claims the file under metaMu
	// before its pwrite, Truncate cuts the disk under it, and an unlink or a
	// rename over the path marks the object first: a local change shows here
	// or lands after these bytes, never under them. A landing over a local
	// rewrite put the peer's old bytes back ("cube([4,4," for "sphere(3);",
	// 4 Oct). The bitmap pointer catches an announce that swapped it.
	c.f.beginDiskWriter()
	var lf *os.File
	err := errBlockFetchIncomplete
	c.f.metaMu.RLock()
	if c.f.Bitmap == c.bm && !c.f.LocalNewer && !c.f.HadEdits && !c.f.WasTruncatedToZero && !c.f.localGone {
		fileMode := os.FileMode(0o644)
		if c.f.stat != nil {
			if m := os.FileMode(c.f.stat.Mode & 0o777); m != 0 {
				fileMode = m
			}
		}
		err = os.MkdirAll(filepath.Dir(realPath), 0o755)
		if err == nil {
			lf, err = openFileShared(realPath, os.O_CREATE|os.O_WRONLY, fileMode)
		}
		if err == nil {
			if info, statErr := lf.Stat(); statErr == nil && info.Size() < c.size {
				_ = lf.Truncate(c.size)
			}
			_, err = lf.WriteAt(data, 0)
		}
	}
	c.f.metaMu.RUnlock()
	if lf != nil {
		c.lf = lf
		c.openPath = realPath
	} else {
		c.f.dropDiskWriter()
	}
	if err != nil {
		c.finish(d, errBlockFetchIncomplete)
		return
	}

	// Write landed before any mark (sparse-hole rule). Re-verify the bitmap
	// is still the one we claimed before marking chunks present.
	c.f.metaMu.RLock()
	cur := c.f.Bitmap
	c.f.metaMu.RUnlock()
	if cur != c.bm {
		c.finish(d, errBlockFetchIncomplete)
		return
	}
	// Mark the chunks the data covers whole: all of a small file, the full
	// chunks of a head.
	cs := int64(c.bm.ChunkSizeBytes())
	for chunk := 0; int64(chunk)*cs < int64(len(data)); chunk++ {
		begin := int64(chunk) * cs
		end := min(begin+cs, c.size)
		if end > int64(len(data)) {
			break
		}
		c.bm.Set(chunk)
		c.bm.SetHash(chunk, xxh3.Hash(data[begin:end]))
	}
	c.f.Download.UpdateProgress(0, len(data))
	c.f.WireBytes.Add(uint64(len(data)))
	c.f.noteLanded()

	c.f.metaMu.Lock()
	if c.f.Bitmap == c.bm && c.bm.IsComplete() {
		c.f.NotLocalSynced = false
	}
	c.f.metaMu.Unlock()

	r.warmFiles.Add(1)
	if int64(len(data)) < c.size {
		r.warmHeads.Add(1)
	}
	c.finish(d, nil)
}
