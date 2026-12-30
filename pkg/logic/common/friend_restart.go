// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

// A friend that restarts mid-session reconnects knowing none of our announces.
// Each instance sends a random per-start id in its handshake (OwnBoot); a new
// id on a reconnect makes this side send again what the friend had heard.

import (
	"context"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
)

// newBootID is session.NewBootID for the constructor, where a local variable
// named session hides the package.
func newBootID() string { return session.NewBootID() }

// friendBootState is the friend's per-start id from the last connection.
type friendBootState struct {
	mu   sync.Mutex
	fp   string // the friend the id belongs to
	boot string // its id, "" when it sent none
}

// note records the friend's id from a connection and reports whether the same
// friend came back with a different id: its process restarted. A fresh connect
// (fresh true) only records. A connection without an id keeps the last one.
func (f *friendBootState) note(fp, boot string, fresh bool) (restarted bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	restarted = !fresh && fp != "" && fp == f.fp && f.boot != "" && boot != "" && boot != f.boot
	if fp != f.fp || boot != "" {
		f.fp, f.boot = fp, boot
	}
	return restarted
}

// teleportAnnounces is what the Teleport folder announced in this session, as
// the friend last heard it: per path the last add or edit that went out, and
// the folders that were made. A remove or a rename that went out updates it.
type teleportAnnounces struct {
	mu    sync.Mutex
	files map[string]*bindings.NotifyRequest
	dirs  map[string]*bindings.NotifyRequest
	// named are the files this session tells the friend about, from the moment
	// the change is queued: the friend can ask for one before the send returns.
	named map[string]struct{}
}

// name keeps path as a file the friend hears about in this session.
func (t *teleportAnnounces) name(path string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.named == nil {
		t.named = make(map[string]struct{})
	}
	t.named[path] = struct{}{}
}

// hasNamed reports that the friend hears about path in this session.
func (t *teleportAnnounces) hasNamed(path string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, ok := t.named[path]
	return ok
}

// forgetNames starts the names of a new session.
func (t *teleportAnnounces) forgetNames() {
	t.mu.Lock()
	t.named = nil
	t.mu.Unlock()
}

// reset forgets everything: a new session starts.
func (t *teleportAnnounces) reset() {
	t.mu.Lock()
	t.files, t.dirs = nil, nil
	t.mu.Unlock()
}

// note applies a batch that went out to the friend.
func (t *teleportAnnounces) note(batch []*bindings.NotifyRequest) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.files == nil {
		t.files = make(map[string]*bindings.NotifyRequest)
		t.dirs = make(map[string]*bindings.NotifyRequest)
	}
	for _, req := range batch {
		if req == nil {
			continue
		}
		switch req.Type &^ (markFresh | markUnsent) {
		case bindings.NotifyType_ADD_FILE, bindings.NotifyType_EDIT_FILE:
			t.files[req.Path] = cloneNotify(req)
		case bindings.NotifyType_REMOVE_FILE:
			delete(t.files, req.Path)
		case bindings.NotifyType_ADD_DIR:
			t.dirs[req.Path] = cloneNotify(req)
		case bindings.NotifyType_REMOVE_DIR:
			delete(t.dirs, req.Path)
			dropUnder(t.dirs, req.Path)
			dropUnder(t.files, req.Path)
		case bindings.NotifyType_RENAME_FILE:
			if f, ok := t.files[req.OldPath]; ok {
				delete(t.files, req.OldPath)
				f.Path = req.Path
				t.files[req.Path] = f
			}
		case bindings.NotifyType_RENAME_DIR:
			if d, ok := t.dirs[req.OldPath]; ok {
				delete(t.dirs, req.OldPath)
				d.Path = req.Path
				t.dirs[req.Path] = d
			}
			moveUnder(t.dirs, req.OldPath, req.Path)
			moveUnder(t.files, req.OldPath, req.Path)
		}
	}
}

// resend returns what the friend had heard, for a friend that knows none of
// it: the folders first, parents before children, then each file as an add
// with the attributes and the base it last went out with.
func (t *teleportAnnounces) resend() []*bindings.NotifyRequest {
	t.mu.Lock()
	defer t.mu.Unlock()
	dirs := make([]*bindings.NotifyRequest, 0, len(t.dirs))
	for _, d := range t.dirs {
		dirs = append(dirs, cloneNotify(d))
	}
	sort.Slice(dirs, func(i, j int) bool {
		di, dj := strings.Count(dirs[i].Path, "/"), strings.Count(dirs[j].Path, "/")
		if di != dj {
			return di < dj
		}
		return dirs[i].Path < dirs[j].Path
	})
	files := make([]*bindings.NotifyRequest, 0, len(t.files))
	for _, f := range t.files {
		c := cloneNotify(f)
		c.Type = bindings.NotifyType_ADD_FILE
		files = append(files, c)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return append(dirs, files...)
}

// cloneNotify copies the fields a resend uses; the record never shares a
// request with the sender.
func cloneNotify(r *bindings.NotifyRequest) *bindings.NotifyRequest {
	c := &bindings.NotifyRequest{
		Type:        r.Type &^ (markFresh | markUnsent),
		Path:        r.Path,
		Name:        r.Name,
		OldPath:     r.OldPath,
		BaseMtimeNs: r.BaseMtimeNs,
	}
	if a := r.GetAttr(); a != nil {
		c.Attr = &bindings.Attr{
			Dev: a.Dev, Ino: a.Ino, Mode: a.Mode, Size: a.Size,
			AccessTime: a.AccessTime, ModificationTime: a.ModificationTime,
			ChangeTime: a.ChangeTime, BirthTime: a.BirthTime, Flags: a.Flags,
		}
	}
	return c
}

// dropUnder deletes every entry under folder dir.
func dropUnder(m map[string]*bindings.NotifyRequest, dir string) {
	prefix := strings.TrimSuffix(dir, "/") + "/"
	for p := range m {
		if strings.HasPrefix(p, prefix) {
			delete(m, p)
		}
	}
}

// moveUnder moves every entry under folder from to the same place under to.
func moveUnder(m map[string]*bindings.NotifyRequest, from, to string) {
	prefix := strings.TrimSuffix(from, "/") + "/"
	moved := make(map[string]*bindings.NotifyRequest)
	for p, r := range m {
		if strings.HasPrefix(p, prefix) {
			delete(m, p)
			r.Path = strings.TrimSuffix(to, "/") + "/" + strings.TrimPrefix(p, prefix)
			moved[r.Path] = r
		}
	}
	for p, r := range moved {
		m[p] = r
	}
}

// noteSentLocalChanges records a batch of the Teleport folder's changes that
// went out to the friend (the FUSE notify worker calls it after a send).
func (kd *KeibiDrop) noteSentLocalChanges(batch []*bindings.NotifyRequest) {
	kd.teleportSent.note(batch)
	kd.recordTeleportOffers(batch)
}

// checkFriendRestart reads the friend's per-start id from the new connection.
// After a reconnect, a new id means a restart: this side resends what the
// friend had heard and reports true. A fresh connect starts a new record.
func (kd *KeibiDrop) checkFriendRestart(logger *slog.Logger, fresh bool) bool {
	kd.mu.Lock()
	s := kd.session
	kd.mu.Unlock()
	if s == nil {
		return false
	}
	fp := s.PeerFingerprint()
	if fp != "" {
		kd.lastFriend.Store(fp)
	}
	if fresh {
		kd.teleportSent.reset()
		kd.friendBoot.note(fp, s.PeerBoot(), true)
		// A new session with a friend offers again the Teleport files of
		// earlier sessions that are still fully here (teleport_offers.go).
		go kd.reofferTeleport(logger, fp)
		return false
	}
	if !kd.friendBoot.note(fp, s.PeerBoot(), false) {
		return false
	}
	logger.Info("The friend restarted during the session: sending again what it had heard")
	go kd.resendToRestartedFriend(logger)
	return true
}

// resendToRestartedFriend sends a friend that restarted what it had heard in
// this session: the shared files (notifyRestoredFiles), then the Teleport
// folder's announces, in BatchNotify batches.
func (kd *KeibiDrop) resendToRestartedFriend(logger *slog.Logger) {
	kd.notifyRestoredFiles(logger)
	reqs := kd.teleportSent.resend()
	if len(reqs) == 0 {
		return
	}
	kd.mu.Lock()
	ctx := kd.ctx
	kd.mu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	sent := 0
	for start, seq := 0, uint64(1); start < len(reqs); start, seq = start+announceBatchSize, seq+1 {
		end := min(start+announceBatchSize, len(reqs))
		if _, err := kd.sendAnnounceBatch(ctx, logger, &bindings.BatchNotifyRequest{
			Notifications: reqs[start:end],
			Seq:           seq,
			Timestamp:     uint64(time.Now().UnixNano()),
		}); err != nil {
			logger.Warn("Sending the Teleport folder again to a restarted friend stopped", "sent", sent, "of", len(reqs), "error", err)
			return
		}
		sent = end
	}
	logger.Info("Sent the Teleport folder again to a restarted friend", "count", sent)
}
