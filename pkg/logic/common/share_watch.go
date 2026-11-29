// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

package common

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	synctracker "github.com/KeibiSoft/KeibiDrop/pkg/sync-tracker"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
)

// In no-FUSE mode the friend reads a shared file from its disk path. While a
// session is up, the watcher stats every shared file and re-announces one whose
// size or mtime moved, with the previous announce as the base.

// shareWatchInterval is the time between two checks of all shared files.
const shareWatchInterval = 2 * time.Second

// shareStamp is the size and modification time of a shared file on disk.
type shareStamp struct {
	size  int64
	mtime int64
}

// retryStamp is a stamp no file has: a name recorded with it is reported as
// changed on the next pass, so a failed announce is sent again.
var retryStamp = shareStamp{size: -1, mtime: -1}

// shareItem is one shared file: its LocalFiles key and its path on disk.
type shareItem struct {
	name string
	path string
}

// shareSeed is the stamp a file had when it was announced.
type shareSeed struct {
	name  string
	stamp shareStamp
}

// shareKickMsg asks the watcher to check one shared file now (name), or
// records the stamps of files just announced (seeds), so an edit right after
// the announce is not taken as the baseline.
type shareKickMsg struct {
	name  string
	seeds []shareSeed
}

// KickShareCheck asks the watcher to check one shared file now. The service
// calls it when the friend opens a shared file.
func (kd *KeibiDrop) KickShareCheck(name string) {
	kd.kickShare(shareKickMsg{name: name})
}

// seedShareWatch records the announced stamps of files, as AddFile and the
// folder scan announce them.
func (kd *KeibiDrop) seedShareWatch(files ...*synctracker.File) {
	seeds := make([]shareSeed, 0, len(files))
	for _, f := range files {
		if f != nil {
			seeds = append(seeds, shareSeed{name: f.RelativePath, stamp: shareStamp{size: int64(f.Size), mtime: int64(f.LastEditTime)}})
		}
	}
	if len(seeds) > 0 {
		kd.kickShare(shareKickMsg{seeds: seeds})
	}
}

// kickShare never blocks: when the queue is full, the next periodic check
// finds the change.
func (kd *KeibiDrop) kickShare(k shareKickMsg) {
	select {
	case kd.shareKick <- k:
	default:
	}
}

// watchSharedFiles checks the shared files every interval and on each kick,
// until ctx ends. Run starts it in no-FUSE mode only. A FUSE sharer announces
// its edits through the mount instead.
func (kd *KeibiDrop) watchSharedFiles(ctx context.Context, every time.Duration) {
	seen := make(map[string]shareStamp)
	var lastSess *session.Session
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		var k shareKickMsg
		full := false
		select {
		case <-ctx.Done():
			return
		case k = <-kd.shareKick:
		case <-t.C:
			full = true
		}
		sess := kd.rpcSession()
		if sess == nil {
			continue
		}
		if sess != lastSess {
			// A new session starts from a new baseline. Edits made while
			// offline belong to the restore path and its announce watermark.
			clear(seen)
			lastSess = sess
		}
		for _, s := range k.seeds {
			seen[s.name] = s.stamp
		}
		if full || k.name != "" {
			kd.checkSharedFiles(ctx, sess, seen, k.name)
		}
	}
}

// reannounce is one changed shared file: the notify to send, the entry after
// the change, and the entry before it, to roll back when the send fails.
type reannounce struct {
	name string
	req  *bindings.NotifyRequest
	file synctracker.File
	prev synctracker.File
}

// checkSharedFiles announces the shared files whose stamp changed since the
// last check (only that one when only is not empty), and returns how many.
func (kd *KeibiDrop) checkSharedFiles(ctx context.Context, sess *session.Session, seen map[string]shareStamp, only string) int {
	st := kd.shareTracker.Load()
	if st == nil {
		return 0
	}
	todo := collectReannounces(st, seen, only, statShareStamp)
	if len(todo) == 0 {
		return 0
	}
	logger := kd.logger.With("method", "watch-shared-files")
	var announced []*synctracker.File
	for i := range todo {
		r := &todo[i]
		// Notify outside the lock: the friend calls back for chunk hashes.
		if _, err := kd.sendNotify(ctx, r.req); err != nil {
			logger.Warn("Failed to announce a changed shared file", "path", r.file.RelativePath, "error", err)
			rollbackReannounce(st, r)
			seen[r.name] = retryStamp
			continue
		}
		logger.Info("Announced a changed shared file", "path", r.file.RelativePath, "size", r.file.Size)
		announced = append(announced, &r.file)
	}
	kd.updateSharedEntries(sess, announced)
	return len(announced)
}

// collectReannounces stats the shared files of st (or only the one named only),
// moves each changed entry to its new size and stamp, and returns the notifies
// to send. A stamp above the disk mtime goes to the disk.
func collectReannounces(st *synctracker.SyncTracker, seen map[string]shareStamp, only string, stat func(string) (shareStamp, bool)) []reannounce {
	var items []shareItem
	st.LocalFilesMu.RLock()
	if only != "" {
		if f, ok := st.LocalFiles[only]; ok && f != nil {
			items = append(items, shareItem{name: only, path: f.RealPathOfFile})
		}
	} else {
		items = make([]shareItem, 0, len(st.LocalFiles))
		for name, f := range st.LocalFiles {
			if f != nil {
				items = append(items, shareItem{name: name, path: f.RealPathOfFile})
			}
		}
	}
	st.LocalFilesMu.RUnlock()

	var out []reannounce
	for _, it := range diffShareStamps(seen, items, only == "", stat) {
		finfo, err := os.Stat(it.path)
		if err != nil || !finfo.Mode().IsRegular() {
			continue
		}
		remote := friendVersion(st, it.name)
		st.LocalFilesMu.Lock()
		f, ok := st.LocalFiles[it.name]
		if !ok || f == nil || f.RealPathOfFile != it.path {
			st.LocalFilesMu.Unlock()
			continue
		}
		prev := *f
		a := shareAnnounceStamp(finfo.ModTime().UnixNano(), int64(prev.LastEditTime), remote)
		f.Size = uint64(finfo.Size())
		f.LastEditTime = uint64(a.stamp)
		now := *f
		st.LocalFilesMu.Unlock()
		if a.raised {
			// The disk takes the stamp, and the watcher with it, so the next
			// check does not take the new mtime for another edit.
			_ = settleShareStamp(it.path, a.stamp)
			seen[it.name] = shareStamp{size: finfo.Size(), mtime: a.stamp}
		}
		out = append(out, reannounce{name: it.name, req: reannounceNotify(prev.RelativePath, finfo, a), file: now, prev: prev})
	}
	return out
}

// rollbackReannounce puts an entry back to its stamp before a failed
// announce, unless something replaced the entry since.
func rollbackReannounce(st *synctracker.SyncTracker, r *reannounce) {
	st.LocalFilesMu.Lock()
	defer st.LocalFilesMu.Unlock()
	f, ok := st.LocalFiles[r.name]
	if ok && f != nil && f.RealPathOfFile == r.file.RealPathOfFile && f.LastEditTime == r.file.LastEditTime {
		f.Size = r.prev.Size
		f.LastEditTime = r.prev.LastEditTime
	}
}

// diffShareStamps records each item's stamp in seen and returns those that
// changed; a first sighting only records. With full, names no longer shared
// leave seen.
func diffShareStamps(seen map[string]shareStamp, items []shareItem, full bool, stat func(string) (shareStamp, bool)) []shareItem {
	if full {
		live := make(map[string]struct{}, len(items))
		for _, it := range items {
			live[it.name] = struct{}{}
		}
		for name := range seen {
			if _, ok := live[name]; !ok {
				delete(seen, name)
			}
		}
	}
	var changed []shareItem
	for _, it := range items {
		if it.path == "" {
			continue
		}
		now, ok := stat(it.path)
		if !ok {
			continue
		}
		prev, known := seen[it.name]
		seen[it.name] = now
		if known && prev != now {
			changed = append(changed, it)
		}
	}
	return changed
}

// statShareStamp returns the stamp of a regular file, and false for anything
// else.
func statShareStamp(path string) (shareStamp, bool) {
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return shareStamp{}, false
	}
	return shareStamp{size: fi.Size(), mtime: fi.ModTime().UnixNano()}, true
}

// addFileNotify builds the ADD_FILE notify for a shared file, with no base:
// the first announce of a file, as AddFile sends it.
func addFileNotify(rel string, finfo os.FileInfo, mtime uint64) *bindings.NotifyRequest {
	atime, btime := statTimes(finfo)
	return &bindings.NotifyRequest{
		Type: bindings.NotifyType(types.AddFile),
		Path: rel,
		Attr: &bindings.Attr{
			Dev:              0,
			Ino:              0,
			Mode:             uint32(finfo.Mode().Perm()) | syscall.S_IFREG,
			Size:             finfo.Size(),
			AccessTime:       atime,
			ModificationTime: mtime,
			ChangeTime:       mtime,
			BirthTime:        btime,
			Flags:            0o444,
		},
	}
}

// reannounceNotify is the ADD_FILE notify for a shared file that changed on
// disk, with a's stamp and base. The base is the previous announce, so a
// friend's newer edit stays as a conflict copy.
func reannounceNotify(rel string, finfo os.FileInfo, a shareAnnounce) *bindings.NotifyRequest {
	req := addFileNotify(rel, finfo, uint64(a.stamp))
	req.BaseMtimeNs = a.base
	return req
}

// shareStampGrain is the coarsest disk time step on the platforms we serve
// (NTFS keeps 100 ns ticks). A stamp this side writes to the disk is a multiple
// of it, so the disk keeps the stamp exactly.
const shareStampGrain = 100

// shareAnnounce is the stamp and base of an announce of a shared file, and
// whether the stamp was raised above the disk mtime (the disk then takes it).
type shareAnnounce struct {
	stamp, base int64
	raised      bool
}

// shareAnnounceStamp stamps a changed file with diskNs, or the next disk grain
// above prevNs and remoteNs when diskNs is not above both: the friend refuses
// an older stamp silently. A diskNs at either one is no edit.
func shareAnnounceStamp(diskNs, prevNs, remoteNs int64) shareAnnounce {
	switch {
	case diskKeeps(diskNs, prevNs):
		return shareAnnounce{stamp: prevNs, base: prevNs}
	case remoteNs > 0 && diskKeeps(diskNs, remoteNs):
		return shareAnnounce{stamp: remoteNs, base: remoteNs}
	}
	if floor := max(prevNs, remoteNs); diskNs <= floor {
		return shareAnnounce{stamp: (floor/shareStampGrain + 1) * shareStampGrain, base: prevNs, raised: true}
	}
	return shareAnnounce{stamp: diskNs, base: prevNs}
}

// diskKeeps reports whether diskNs is the stamp ns as a disk with
// shareStampGrain ticks keeps it.
func diskKeeps(diskNs, ns int64) bool {
	return diskNs <= ns && diskNs > ns-shareStampGrain
}

// friendVersion is the stamp of the friend's newest announce of rel, or 0.
// The friend's paths can carry a leading slash.
func friendVersion(st *synctracker.SyncTracker, rel string) int64 {
	rel = strings.TrimPrefix(rel, "/")
	st.RemoteFilesMu.RLock()
	defer st.RemoteFilesMu.RUnlock()
	for _, k := range [...]string{rel, "/" + rel} {
		if f, ok := st.RemoteFiles[k]; ok && f != nil {
			return int64(f.LastEditTime)
		}
	}
	return 0
}

// settleShareStamp sets the disk copy's mtime to the announced stamp, as the
// mount's settleLocalStamp does, so after a restart the file reads as
// unchanged. The access time stays.
func settleShareStamp(path string, stamp int64) error {
	return os.Chtimes(filepath.Clean(path), time.Time{}, time.Unix(0, stamp))
}

// updateSharedEntries moves the stored size and mtime of the announced files
// forward in one write. It appends only a file the store lacks, so a busy file
// does not grow the store.
func (kd *KeibiDrop) updateSharedEntries(sess *session.Session, files []*synctracker.File) {
	if len(files) == 0 || sess == nil || kd.sharedStore == nil || kd.dlRegistry == nil {
		return
	}
	tag := kd.dlRegistry.peerTag(sess.ExpectedPeerFingerprint, kd.registryKey)
	entries := kd.sharedStore.Load()
	for _, f := range files {
		found := false
		for i := range entries {
			if entries[i].PeerTag == tag && entries[i].Path == f.RealPathOfFile {
				entries[i].Size = f.Size
				entries[i].ModTime = f.LastEditTime
				found = true
			}
		}
		if !found {
			entries = append(entries, sharedEntry{
				PeerTag: tag,
				Path:    f.RealPathOfFile,
				Size:    f.Size,
				ModTime: f.LastEditTime,
				Rel:     f.RelativePath,
			})
		}
	}
	kd.sharedStore.Save(entries)
}
