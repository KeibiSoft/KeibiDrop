// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !android

package filesystem

import (
	"strings"
	"time"

	"github.com/KeibiSoft/KeibiDrop/pkg/types"
)

// renamedAwayWindow is how long a rename here explains a friend's announce of
// the old name: the friend sent it before our rename reached it.
var renamedAwayWindow = 30 * time.Second

// renamedAway is a name this side renamed a file away from.
type renamedAway struct {
	to       string
	versions [2]int64 // the file's stamps as it left: the friend's version and this side's identity
	at       time.Time
}

// noteRenamedAway records that this side renamed the file at from to to. A
// friend's announce of from that arrives after it is a late one (RenamedAway).
func (d *Dir) noteRenamedAway(from, to string, versions [2]int64) {
	r := d.Root
	if r == nil {
		r = d
	}
	r.renamedMu.Lock()
	defer r.renamedMu.Unlock()
	r.renamed.note(from, renamedAway{to: to, versions: versions, at: time.Now()})
	r.renamed.forget(to) // the new name is a live entry
}

// RenamedAway reports where this side renamed the file at path to, less than
// renamedAwayWindow ago, and the version stamps the file carried then (zero
// where unknown).
func (d *Dir) RenamedAway(path string) (to string, versions [2]int64, ok bool) {
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	r := d.Root
	if r == nil {
		r = d
	}
	r.renamedMu.Lock()
	defer r.renamedMu.Unlock()
	v, found := r.renamed.get(path)
	if !found || time.Since(v.at) > renamedAwayWindow {
		return "", versions, false
	}
	return v.to, v.versions, true
}

// removedFile is a name this side removed a file from.
type removedFile struct {
	versions [2]int64 // the file's stamps as it went: the friend's version and this side's identity
	size     int64
	base     int64 // the newest version whose bytes this side held, as swapStamps gives it
	at       time.Time
}

// noteRemovedHere records that this side removes the file at path. A friend
// announces a new file a moment after it wrote it, so an announce of that
// version can arrive after the remove here: it is a late one (RemovedHere).
// A late announce comes about a second after its remove, so the list keeps
// the newest names and drops the oldest when it is full.
func (d *Dir) noteRemovedHere(path string, versions [2]int64, size, base int64) {
	if versions == [2]int64{} {
		return // no stamp to know a late announce by
	}
	r := d.Root
	if r == nil {
		r = d
	}
	r.renamedMu.Lock()
	defer r.renamedMu.Unlock()
	r.removedHere.note(path, removedFile{versions: versions, size: size, base: base, at: time.Now()})
}

// NoteRemovedWhileAway records a remove made here while no session ran, as
// the next session tells the friend: a friend's offer of that version in the
// same moment is a late one (RemovedHere), and the name does not come back.
func (d *Dir) NoteRemovedWhileAway(path string, version, size int64) {
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	d.noteRemovedHere(path, [2]int64{version, 0}, size, 0)
}

// replacedStamps returns the stamps a create of path starts from when this
// side removed a file there: git checkout and a save by replace remove a file
// and create it again. base is the newest version whose bytes this side held
// (-1 when it held none), friendNs the friend's version it had seen. No clock
// limits the record: a create needs the name absent here, so a version that
// reached this side after the remove went again before the create, here
// (a newer record) or on the friend's side (it holds no version to judge).
func (d *Dir) replacedStamps(path string) (base, friendNs int64, ok bool) {
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	r := d.Root
	if r == nil {
		r = d
	}
	r.renamedMu.Lock()
	defer r.renamedMu.Unlock()
	v, found := r.removedHere.get(path)
	if !found {
		return 0, 0, false
	}
	return v.base, v.versions[0], true
}

// forgetRemovedHere takes the record of path back: the remove did not happen.
func (d *Dir) forgetRemovedHere(path string) {
	r := d.Root
	if r == nil {
		r = d
	}
	r.renamedMu.Lock()
	r.removedHere.forget(path)
	r.renamedMu.Unlock()
}

// RemovedHere reports the version stamps and the size of the file this side
// removed at path less than renamedAwayWindow ago (zero where unknown).
func (d *Dir) RemovedHere(path string) (versions [2]int64, size int64, ok bool) {
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	r := d.Root
	if r == nil {
		r = d
	}
	r.renamedMu.Lock()
	defer r.renamedMu.Unlock()
	v, found := r.removedHere.get(path)
	if !found || time.Since(v.at) > renamedAwayWindow {
		return versions, 0, false
	}
	return v.versions, v.size, true
}

// versionsOf returns the stamps and the size the file at path carries now:
// the friend's version and this side's identity (zero where unknown).
func (d *Dir) versionsOf(path string) (versions [2]int64, size int64) {
	d.RemoteFilesLock.RLock()
	f := d.RemoteFiles[path]
	d.RemoteFilesLock.RUnlock()
	if f == nil {
		d.AfmLock.RLock()
		f = d.AllFileMap[path]
		d.AfmLock.RUnlock()
	}
	if f == nil {
		return versions, 0
	}
	f.metaMu.Lock()
	versions[0] = f.RemoteMtimeNs
	if f.stat != nil {
		versions[1] = f.stat.Mtim.Sec*1e9 + f.stat.Mtim.Nsec
		size = f.stat.Size
	}
	f.metaMu.Unlock()
	return versions, size
}

// HasFileEntry reports whether path is a file this side knows, its own or a
// friend's.
func (d *Dir) HasFileEntry(path string) bool {
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	r := d.Root
	if r == nil {
		r = d
	}
	r.RemoteFilesLock.RLock()
	_, remote := r.RemoteFiles[path]
	r.RemoteFilesLock.RUnlock()
	r.AfmLock.RLock()
	_, local := r.AllFileMap[path]
	r.AfmLock.RUnlock()
	return remote || local
}

// AnnounceIfNewer announces this side's file at path when it is newer than
// friendNs, with friendNs as the base. It reports whether it announced.
func (d *Dir) AnnounceIfNewer(path string, friendNs int64) bool {
	r := d.Root
	if r == nil {
		r = d
	}
	r.AfmLock.RLock()
	f, ok := r.AllFileMap[path]
	r.AfmLock.RUnlock()
	if !ok || !r.hasOnLocalChange() {
		return false
	}
	f.metaMu.Lock()
	if f.stat == nil || f.stat.Mtim.Sec*1e9+f.stat.Mtim.Nsec <= friendNs {
		f.metaMu.Unlock()
		return false
	}
	st := *f.stat
	ns := st.Mtim.Sec*1e9 + st.Mtim.Nsec
	if ns > f.LastAnnouncedMtimeNs {
		f.LastAnnouncedMtimeNs = ns
	}
	f.metaMu.Unlock()
	r.OnLocalChange(types.FileEvent{
		Path:        path,
		Action:      types.EditFile,
		Attr:        types.StatToAttr(&st),
		BaseMtimeNs: friendNs,
	})
	return true
}
