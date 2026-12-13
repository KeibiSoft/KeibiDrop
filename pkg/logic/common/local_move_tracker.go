// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: Keeps the tracker of the friend's files in step with a local rename or
// ABOUTME: delete, so a refill from the tracker cannot bring back an old name.

package common

import (
	"path"
	"strings"

	synctracker "github.com/KeibiSoft/KeibiDrop/pkg/sync-tracker"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
)

// The mode bits a FileEvent's Attr carries: the POSIX values on every
// platform, as the mount's Stat_t has them.
const (
	posixTypeMask = 0o170000
	posixDir      = 0o040000
)

// followLocalMove applies a local rename or delete of a friend's file to the
// tracker. Every new session and every mount refill the tree from the tracker
// (BackfillRemoteFilesIntoFS). The mount re-keys its own maps on a rename, but
// an entry left in the tracker at the old name came back there after the next
// reconnect as an empty file the friend no longer has (13 Dec, kdlink inbox).
// Other events return at the switch: no lock, no map access.
func (kd *KeibiDrop) followLocalMove(event types.FileEvent) {
	st := kd.SyncTracker
	if st == nil {
		return
	}
	switch event.Action {
	case types.RenameFile, types.RenameDir:
		if event.OldPath == "" || event.OldPath == event.Path {
			return
		}
		// A folder travels as RenameFile: its mode tells it apart.
		isDir := event.Action == types.RenameDir ||
			(event.Attr != nil && event.Attr.Mode&posixTypeMask == posixDir)
		st.RemoteFilesMu.Lock()
		moveTracked(st.RemoteFiles, event.OldPath, event.Path, isDir)
		st.RemoteFilesMu.Unlock()
	case types.RemoveFile:
		st.RemoteFilesMu.Lock()
		for _, k := range trackerKeys(event.Path) {
			delete(st.RemoteFiles, k)
		}
		st.RemoteFilesMu.Unlock()
	}
}

// trackerKeys gives the two shapes a tracker key can have: the friend's
// announce names a path with a leading slash or without one.
func trackerKeys(p string) [2]string {
	bare := strings.TrimPrefix(p, "/")
	return [2]string{"/" + bare, bare}
}

// moveTracked re-keys the entry at oldPath to newPath, in the shape the entry
// has. For a folder it also re-keys every entry under it. The caller holds
// the tracker's lock.
func moveTracked(m map[string]*synctracker.File, oldPath, newPath string, isDir bool) {
	olds, news := trackerKeys(oldPath), trackerKeys(newPath)
	for i := range olds {
		if f, ok := m[olds[i]]; ok {
			delete(m, olds[i])
			rekeyTracked(m, f, news[i])
		}
		if !isDir {
			continue
		}
		prefix := olds[i] + "/"
		var under []string
		for k := range m {
			if strings.HasPrefix(k, prefix) {
				under = append(under, k)
			}
		}
		for _, k := range under {
			f := m[k]
			delete(m, k)
			rekeyTracked(m, f, news[i]+k[len(olds[i]):])
		}
	}
}

func rekeyTracked(m map[string]*synctracker.File, f *synctracker.File, key string) {
	f.RelativePath = key
	f.Name = path.Base(key)
	m[key] = f
}
