//go:build !android

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ClearFiles empties the handle table when another friend connects, but the system
// keeps the handles that programs have open. A read on such a handle used to fall to the
// raw cache file and got the zeros of its holes. The handles are remembered
// here: the first read on one opens the path again, as a new open does, and
// goes through that handle until the system releases its own.

package filesystem

import (
	"os"
	"path/filepath"
	"runtime"
	"sync"

	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
)

// heldHandle is a handle that ClearFiles dropped while programs had it open.
type heldHandle struct {
	reopenMu sync.Mutex // one reopen at a time; taken before OpenMapLock
	opens    int32      // opens the system has not released; under OpenMapLock
	live     uint64     // the handle reads go through, 0 before the first; under OpenMapLock
}

// holdHandlesLocked remembers the open handles before ClearFiles drops the
// table. OpenMapLock is held. Not on Windows: WinFsp does not keep the handle
// of each open apart, so its releases cannot be counted. Read finds the file
// by its path there.
func (d *Dir) holdHandlesLocked() {
	// The table goes, and with it the count of each file: an open that is under
	// way still has the old file object and registers a handle on it, and a count
	// left behind would keep that handle, and its edits, from ever closing.
	defer func() {
		for _, e := range d.OpenFileHandlers {
			if e.File != nil {
				e.File.openFileCounter.Reset()
			}
		}
	}()
	if runtime.GOOS == "windows" {
		return
	}
	held := make(map[uint64]*heldHandle, len(d.heldHandles)+len(d.OpenFileHandlers))
	// A handle opened here for a held one is not known to the system.
	ours := make(map[uint64]int32)
	for id, h := range d.heldHandles {
		if h.live != 0 {
			ours[h.live]++
			h.live = 0
		}
		held[id] = h
	}
	for id, e := range d.OpenFileHandlers {
		if n := e.opens() - ours[id]; n > 0 {
			held[id] = &heldHandle{opens: n}
		}
	}
	d.heldHandles = held
}

// liveHandleLocked returns the handle that reads of a held fh go through, and
// false while it has none. OpenMapLock is held.
func (d *Dir) liveHandleLocked(h *heldHandle) (uint64, bool) {
	if h.live == 0 {
		return 0, false
	}
	_, ok := d.OpenFileHandlers[h.live]
	return h.live, ok
}

// reopenHeld returns the handle a read on fh goes through. An fh that is not
// held comes back as it is. A held one opens its path again when it has no
// live handle: without a friend that open finds the cache copy and its
// sidecar, so a read of a part never fetched fails. An error is always EIO:
// the program has its handle, so "no permission" or "no such file" would
// mislead it.
func (d *Dir) reopenHeld(path string, fh uint64) (live uint64, errCode int) {
	d.OpenMapLock.RLock()
	h := d.heldHandles[fh]
	if h == nil {
		d.OpenMapLock.RUnlock()
		return fh, 0
	}
	live, ok := d.liveHandleLocked(h)
	d.OpenMapLock.RUnlock()
	if ok {
		return live, 0
	}

	h.reopenMu.Lock()
	defer h.reopenMu.Unlock()
	d.OpenMapLock.RLock()
	live, ok = d.liveHandleLocked(h)
	d.OpenMapLock.RUnlock()
	if ok {
		return live, 0
	}
	fi := &winfuse.FileInfo_t{Flags: winfuse.O_RDONLY}
	if rc := d.OpenEx(path, fi); rc != 0 {
		d.logger.Debug("A handle from before the disconnect could not be opened again", "path", path, "fh", fh, "errc", rc)
		return 0, -winfuse.EIO
	}
	d.OpenMapLock.Lock()
	_, open := d.OpenFileHandlers[fi.Fh]
	if d.heldHandles[fh] == h && open {
		h.live = fi.Fh
		d.OpenMapLock.Unlock()
		return fi.Fh, 0
	}
	d.OpenMapLock.Unlock()
	// Another disconnect or the last release of fh ran during the open.
	d.Release(path, fi.Fh)
	return 0, -winfuse.EIO
}

// releaseHeldLocked counts one release of a held fh. After the last one it
// returns the handle its reads went through, for Release to close; false when
// there is nothing to close. OpenMapLock is held for writing.
func (d *Dir) releaseHeldLocked(fh uint64) (uint64, *HandleEntry, bool) {
	h := d.heldHandles[fh]
	if h == nil {
		return fh, nil, false
	}
	if h.opens--; h.opens > 0 {
		return fh, nil, false
	}
	delete(d.heldHandles, fh)
	e, ok := d.OpenFileHandlers[h.live]
	return h.live, e, ok
}

// cacheLacks reports that the cache copy of path has a hole in the first n
// bytes from offset: its bitmap, or its sidecar while no entry is known, does
// not mark them. A file without either is a local one and has no holes.
func (d *Dir) cacheLacks(path string, offset int64, n int) bool {
	d.AfmLock.RLock()
	f := d.AllFileMap[path]
	d.AfmLock.RUnlock()
	if f == nil {
		d.RemoteFilesLock.RLock()
		f = d.RemoteFiles[path]
		d.RemoteFilesLock.RUnlock()
	}
	var bm *ChunkBitmap
	if f != nil {
		f.metaMu.RLock()
		if f.NotLocalSynced {
			bm = f.Bitmap
		}
		f.metaMu.RUnlock()
	} else {
		localPath := filepath.Clean(filepath.Join(d.LocalDownloadFolder, path))
		st, err := os.Stat(localPath)
		if err != nil {
			return false // the open that follows reports it
		}
		if bm, _, err = LoadSidecar(BitmapPath(localPath), st.Size()); err != nil {
			return false
		}
	}
	if bm == nil {
		return false
	}
	return !bm.HasRange(offset, int(min(int64(n), bm.FileSize()-offset)))
}
