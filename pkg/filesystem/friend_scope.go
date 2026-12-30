//go:build !android

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: Whose copies Teleport shows. A copy of a friend's file remembers the
// ABOUTME: friend; a session with another friend does not show, serve or change it.

package filesystem

import (
	"errors"
	"os"

	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
)

// setFriend says whose session Teleport shows from now on.
func (d *Dir) setFriend(tag FriendTag) { d.friendNow.Store(&tag) }

// othersCopy reports that f came from a friend other than the one Teleport
// shows now. Before the first session nothing does.
func (d *Dir) othersCopy(f *File) bool {
	now := d.friendNow.Load()
	if now == nil || f == nil {
		return false
	}
	f.metaMu.RLock()
	defer f.metaMu.RUnlock()
	return f.friend != FriendTag{} && f.friend != *now
}

// wroteHere reports that this side wrote what f holds: a file of its own, or an
// edit of a friend's.
func (f *File) wroteHere() bool {
	if f == nil {
		return false
	}
	f.metaMu.RLock()
	defer f.metaMu.RUnlock()
	return f.LocalNewer
}

// OthersCopy reports that the name holds a copy of another friend's file, also
// one that only the disk knows. The friend of this session may not read, rename
// or remove it, and is not offered it. A name this friend announced is theirs.
func (d *Dir) OthersCopy(path string) bool {
	if d.friendNow.Load() == nil {
		return false
	}
	d.RemoteFilesLock.RLock()
	_, theirs := d.RemoteFiles[path]
	d.RemoteFilesLock.RUnlock()
	if theirs {
		return false
	}
	d.AfmLock.RLock()
	f := d.AllFileMap[path]
	d.AfmLock.RUnlock()
	if f == nil {
		if f = d.adoptFromDisk(path); f == nil {
			return false
		}
		d.AfmLock.Lock()
		if cur, ok := d.AllFileMap[path]; ok {
			f = cur
		} else {
			d.AllFileMap[path] = f
		}
		d.AfmLock.Unlock()
	}
	return d.othersCopy(f)
}

// FriendAnnounced reports that the friend Teleport shows announced path, in
// this session or in the last one with the same friend.
func (d *Dir) FriendAnnounced(path string) bool {
	d.RemoteFilesLock.RLock()
	defer d.RemoteFilesLock.RUnlock()
	_, ok := d.RemoteFiles[path]
	return ok
}

// sameVersion reports that f holds the version the announce describes, whoever
// announces it: the size and the time agree to the nanosecond.
func (f *File) sameVersion(announced *winfuse.Stat_t) bool {
	f.metaMu.RLock()
	defer f.metaMu.RUnlock()
	return announced != nil && f.stat != nil && f.Bitmap != nil && f.Bitmap.FileSize() == announced.Size &&
		f.HeldMtimeNs != 0 && f.HeldMtimeNs == announced.Mtim.Sec*1e9+announced.Mtim.Nsec
}

// MarkEditedHere gives path back the state of an edit this side made to the
// friend's version base and the friend has not judged. Only a file this run does
// not know needs it.
func (d *Dir) MarkEditedHere(path string, base int64) {
	d.AfmLock.RLock()
	_, known := d.AllFileMap[path]
	d.AfmLock.RUnlock()
	if known {
		return
	}
	f := d.adoptFromDisk(path)
	if f == nil {
		if f = d.adoptOwnFile(path); f == nil {
			return
		}
	}
	f.metaMu.Lock()
	f.LocalNewer = true
	f.EditBaseMtimeNs = base
	f.metaMu.Unlock()
	d.AfmLock.Lock()
	if _, known := d.AllFileMap[path]; !known {
		d.AllFileMap[path] = f
	}
	d.AfmLock.Unlock()
}

// MakeRoom takes another friend's copy off a name that this session needs.
func (d *Dir) MakeRoom(path string) error {
	if !d.OthersCopy(path) {
		return nil
	}
	d.AfmLock.Lock()
	defer d.AfmLock.Unlock()
	return d.makeRoomLocked(path)
}

// makeRoomLocked is MakeRoom for a name whose entry is known. A part of a file
// goes: its friend still has it. A whole copy, or an edit that friend never got,
// moves to a conflict name with its sidecar: it stays on this disk and out of
// this session. On an error everything is as it was. AfmLock is held.
func (d *Dir) makeRoomLocked(path string) error {
	f := d.AllFileMap[path]
	if !d.othersCopy(f) {
		return nil
	}
	f.metaMu.RLock()
	real := f.RealPathOfFile
	keep := f.LocalNewer || f.HadEdits || f.Bitmap == nil || f.Bitmap.IsComplete() ||
		(f.Ledger != nil && f.Ledger.AnyDirty())
	f.metaMu.RUnlock()
	f.sidecarMu.Lock() // no late write of a sidecar for the name
	if f.sidecarTimer != nil {
		f.sidecarTimer.Stop()
		f.sidecarTimer = nil
	}
	f.sidecarMu.Unlock()
	if keep {
		f.flushSidecar() // it names the friend, and it moves along
		_, moved, err := d.preserveLoserBytes(d.logger, path, real)
		if err != nil {
			return err
		}
		if err := os.Rename(BitmapPath(real), BitmapPath(moved)); err != nil && !errors.Is(err, os.ErrNotExist) {
			d.logger.Warn("The sidecar of another friend's copy did not move along", "path", path, "error", err)
		}
	} else if err := os.Remove(real); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	dropSidecar(real)
	delete(d.AllFileMap, path)
	return nil
}
