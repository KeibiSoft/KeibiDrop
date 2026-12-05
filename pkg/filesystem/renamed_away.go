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
	now := time.Now()
	r.renamedMu.Lock()
	defer r.renamedMu.Unlock()
	if r.renamed == nil {
		r.renamed = make(map[string]renamedAway)
	}
	for k, v := range r.renamed {
		if now.Sub(v.at) > renamedAwayWindow {
			delete(r.renamed, k)
		}
	}
	r.renamed[from] = renamedAway{to: to, versions: versions, at: now}
	delete(r.renamed, to) // the new name is a live entry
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
	v, found := r.renamed[path]
	if !found || time.Since(v.at) > renamedAwayWindow {
		return "", versions, false
	}
	return v.to, v.versions, true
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
