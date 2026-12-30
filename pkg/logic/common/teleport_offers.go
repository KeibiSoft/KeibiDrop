// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

// Teleport files offered to a friend in earlier sessions are offered again in a
// new session and after the friend restarts. The record is encrypted beside the
// shared-files store. Only files fully on this side's disk are offered.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
)

// teleportOffer is one Teleport file as a friend last heard it.
type teleportOffer struct {
	Size    uint64    `json:"s"`
	ModTime uint64    `json:"m"` // the stamp that went out
	Kind    offerKind `json:"k,omitempty"`
}

// offerKind says what an offer is. A change made while no session ran is kept
// as one of the last four (teleport_away.go).
type offerKind uint8

const (
	offerFile    offerKind = iota // a file the friend heard at ModTime
	offerDir                      // a folder
	offerNew                      // a file the friend never heard of
	offerGone                     // a file removed here; the friend holds ModTime
	offerGoneDir                  // a folder removed here
	offerEdited                   // the friend's file, edited here; the friend holds ModTime
)

// teleportOfferEntry is one line of the store.
type teleportOfferEntry struct {
	PeerTag [16]byte  `json:"t"`
	Path    string    `json:"p"`
	Size    uint64    `json:"s"`
	ModTime uint64    `json:"m"`
	Kind    offerKind `json:"k,omitempty"`
}

// teleportOffersStore persists the offers of every friend, encrypted at rest in
// the config folder, never in the shared or Teleport folder.
type teleportOffersStore struct {
	path string
	key  []byte
}

func newTeleportOffersStore(configDir string, masterKey []byte) *teleportOffersStore {
	if configDir == "" || len(masterKey) == 0 {
		return nil
	}
	h := sha256.Sum256(append(append([]byte(nil), masterKey...), "teleport-offers-store"...))
	return &teleportOffersStore{
		path: filepath.Clean(filepath.Join(configDir, ".kd_teleport_offers")),
		key:  h[:],
	}
}

// Save writes every friend's offers; with none it removes the file.
func (s *teleportOffersStore) Save(all map[[16]byte]map[string]teleportOffer) {
	if s == nil {
		return
	}
	var entries []teleportOfferEntry
	for tag, offers := range all {
		for p, o := range offers {
			entries = append(entries, teleportOfferEntry{PeerTag: tag, Path: p, Size: o.Size, ModTime: o.ModTime, Kind: o.Kind})
		}
	}
	if len(entries) == 0 {
		_ = os.Remove(s.path)
		return
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].PeerTag != entries[j].PeerTag {
			return string(entries[i].PeerTag[:]) < string(entries[j].PeerTag[:])
		}
		return entries[i].Path < entries[j].Path
	})
	data, _ := json.Marshal(entries)
	ct, err := encryptAESGCM(s.key, data)
	if err != nil {
		return
	}
	_ = os.WriteFile(s.path, ct, 0o600) // #nosec G306
}

// Load reads every friend's offers; a file another key wrote reads as empty.
func (s *teleportOffersStore) Load() map[[16]byte]map[string]teleportOffer {
	out := make(map[[16]byte]map[string]teleportOffer)
	if s == nil {
		return out
	}
	data, err := os.ReadFile(s.path) // #nosec G304 -- our own file in the config folder
	if err != nil {
		return out
	}
	pt, err := decryptAESGCM(s.key, data)
	if err != nil {
		return out
	}
	var entries []teleportOfferEntry
	if json.Unmarshal(pt, &entries) != nil {
		return out
	}
	for _, e := range entries {
		if out[e.PeerTag] == nil {
			out[e.PeerTag] = make(map[string]teleportOffer)
		}
		out[e.PeerTag][e.Path] = teleportOffer{Size: e.Size, ModTime: e.ModTime, Kind: e.Kind}
	}
	return out
}

// teleportOffersSaveDelay coalesces saves: a git clone sends a batch every few
// milliseconds, and each save rewrites the whole store.
const teleportOffersSaveDelay = 2 * time.Second

// teleportOffers is the store's content in memory, loaded on first use, saved
// a short while after a change.
type teleportOffers struct {
	mu     sync.Mutex
	store  *teleportOffersStore
	loaded bool
	all    map[[16]byte]map[string]teleportOffer
	timer  *time.Timer
}

// use loads the store's content once.
func (o *teleportOffers) use(store *teleportOffersStore) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.loaded || store == nil {
		return
	}
	o.store, o.all, o.loaded = store, store.Load(), true
}

// note applies a batch that went out to the friend with tag.
func (o *teleportOffers) note(tag [16]byte, batch []*bindings.NotifyRequest) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.all == nil {
		o.all = make(map[[16]byte]map[string]teleportOffer)
	}
	m := o.all[tag]
	if m == nil {
		m = make(map[string]teleportOffer)
		o.all[tag] = m
	}
	for _, req := range batch {
		if req == nil {
			continue
		}
		switch req.Type &^ (markFresh | markUnsent) {
		case bindings.NotifyType_ADD_FILE, bindings.NotifyType_EDIT_FILE:
			a := req.GetAttr()
			m[req.Path] = teleportOffer{Size: uint64(max(a.GetSize(), 0)), ModTime: a.GetModificationTime()} // #nosec G115 -- a size is never negative
		case bindings.NotifyType_ADD_DIR:
			if _, ok := m[req.Path]; !ok {
				m[req.Path] = teleportOffer{Kind: offerDir}
			}
		case bindings.NotifyType_REMOVE_FILE:
			delete(m, req.Path)
		case bindings.NotifyType_REMOVE_DIR:
			prefix := strings.TrimSuffix(req.Path, "/") + "/"
			delete(m, strings.TrimSuffix(req.Path, "/"))
			for p := range m {
				if strings.HasPrefix(p, prefix) {
					delete(m, p)
				}
			}
		case bindings.NotifyType_RENAME_FILE, bindings.NotifyType_RENAME_DIR:
			// A folder travels as RENAME_FILE too: its mode tells it apart.
			if req.Type == bindings.NotifyType_RENAME_DIR ||
				(req.Attr != nil && req.Attr.Mode&posixTypeMask == posixDir) {
				renameDirOffers(m, req.OldPath, req.Path)
			} else if v, ok := m[req.OldPath]; ok {
				delete(m, req.OldPath)
				m[req.Path] = v
			}
		}
	}
	o.saveLaterLocked()
}

// renameDirOffers moves the folder's own offer and every offer under it.
func renameDirOffers(m map[string]teleportOffer, oldPath, newPath string) {
	from, to := strings.TrimSuffix(oldPath, "/")+"/", strings.TrimSuffix(newPath, "/")+"/"
	if v, ok := m[strings.TrimSuffix(oldPath, "/")]; ok {
		delete(m, strings.TrimSuffix(oldPath, "/"))
		m[strings.TrimSuffix(newPath, "/")] = v
	}
	moved := make(map[string]teleportOffer)
	for p, v := range m {
		if strings.HasPrefix(p, from) {
			delete(m, p)
			moved[to+strings.TrimPrefix(p, from)] = v
		}
	}
	for p, v := range moved {
		m[p] = v
	}
}

// forFriend returns a copy of the offers to the friend with tag.
func (o *teleportOffers) forFriend(tag [16]byte) map[string]teleportOffer {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make(map[string]teleportOffer, len(o.all[tag]))
	for p, v := range o.all[tag] {
		out[p] = v
	}
	return out
}

// onlyOthers reports that another friend was offered path and the friend with
// tag never was.
func (o *teleportOffers) onlyOthers(tag [16]byte, path string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, ok := o.all[tag][path]; ok {
		return false
	}
	for _, m := range o.all {
		if _, ok := m[path]; ok {
			return true
		}
	}
	return false
}

// replace sets the offers to the friend with tag.
func (o *teleportOffers) replace(tag [16]byte, m map[string]teleportOffer) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.all == nil {
		o.all = make(map[[16]byte]map[string]teleportOffer)
	}
	o.all[tag] = m
	o.saveLaterLocked()
}

// saveLaterLocked schedules one save; o.mu held.
func (o *teleportOffers) saveLaterLocked() {
	if o.store == nil || o.timer != nil {
		return
	}
	o.timer = time.AfterFunc(teleportOffersSaveDelay, o.saveNow)
}

// saveNow writes the store with what is in memory now.
func (o *teleportOffers) saveNow() {
	o.mu.Lock()
	o.timer = nil
	store := o.store
	snap := make(map[[16]byte]map[string]teleportOffer, len(o.all))
	for tag, m := range o.all {
		c := make(map[string]teleportOffer, len(m))
		for p, v := range m {
			c[p] = v
		}
		snap[tag] = c
	}
	o.mu.Unlock()
	store.Save(snap)
}

// saveTeleportOffers writes the offers before the app exits, with what the
// notify worker still held: the store saves a while after a change.
func (kd *KeibiDrop) saveTeleportOffers() {
	kd.mu.Lock()
	done := kd.notifyDone
	kd.mu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-time.After(teleportOffersSaveDelay):
		}
	}
	kd.teleportOffers.saveNow()
}

// teleportOfferTag is the store's tag for the friend fp, or false when this
// side cannot keep offers: no Teleport folder, no persistent identity, or an
// incognito session.
func (kd *KeibiDrop) teleportOfferTag(fp string) ([16]byte, bool) {
	if !kd.IsFUSE || kd.Incognito || kd.teleportStore == nil || kd.dlRegistry == nil || len(kd.registryKey) == 0 || fp == "" {
		return [16]byte{}, false
	}
	kd.teleportOffers.use(kd.teleportStore)
	return kd.dlRegistry.peerTag(fp, kd.registryKey), true
}

// recordTeleportOffers keeps what the Teleport folder sent to the friend of the
// current session, for a later session with the same friend.
func (kd *KeibiDrop) recordTeleportOffers(batch []*bindings.NotifyRequest) {
	kd.mu.Lock()
	s := kd.session
	kd.mu.Unlock()
	if s == nil {
		return
	}
	if tag, ok := kd.teleportOfferTag(s.PeerFingerprint()); ok {
		kd.teleportOffers.note(tag, batch)
	}
}

// offeredOnlyElsewhere reports that path is a Teleport file of this side that
// other friends were offered and the friend of this session was not, now or
// before. Whoever knew its name could fetch it: a contract made for one friend
// went to the next one (2026-12-30). A file without a record is served as before.
func (kd *KeibiDrop) offeredOnlyElsewhere(path string) bool {
	kd.mu.Lock()
	s := kd.session
	kd.mu.Unlock()
	if s == nil || kd.teleportSent.hasNamed(path) || kd.friendAnnounced(path) {
		return false
	}
	tag, ok := kd.teleportOfferTag(s.PeerFingerprint())
	return ok && kd.teleportOffers.onlyOthers(tag, path)
}

// friendAnnounced reports whether the friend announced the path itself.
func (kd *KeibiDrop) friendAnnounced(path string) bool {
	if kd.SyncTracker == nil {
		return false
	}
	kd.SyncTracker.RemoteFilesMu.RLock()
	defer kd.SyncTracker.RemoteFilesMu.RUnlock()
	_, _, ok := kd.remoteFileLocked(strings.TrimPrefix(path, "/"))
	return ok
}

// reofferTeleport offers the friend fp again the Teleport files it was offered
// in earlier sessions and that are still fully on this side's disk, and forgets
// the rest. It returns how many went out.
func (kd *KeibiDrop) reofferTeleport(logger *slog.Logger, fp string) int {
	tag, ok := kd.teleportOfferTag(fp)
	if !ok {
		return 0
	}
	offers := kd.teleportOffers.forFriend(tag)
	if len(offers) == 0 {
		return 0
	}
	paths := make([]string, 0, len(offers))
	for p := range offers {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	keep := make(map[string]teleportOffer, len(offers))
	reqs := make([]*bindings.NotifyRequest, 0, len(offers))
	var removes []*bindings.NotifyRequest
	for _, p := range paths {
		o := offers[p]
		switch o.Kind {
		case offerGone:
			// A remove made while no session ran goes first, with the version
			// the friend holds: the friend removes only that version. A friend's
			// offer of that version in the same moment stays out.
			keep[p] = o
			removes = append(removes, &bindings.NotifyRequest{
				Type: bindings.NotifyType_REMOVE_FILE, Path: p, BaseMtimeNs: int64(o.ModTime), // #nosec G115 -- Unix nanoseconds fit
			})
			kd.guardRemovedWhileAway(p, int64(o.ModTime), int64(o.Size)) // #nosec G115 -- a stamp and a size fit
			continue
		case offerGoneDir:
			keep[p] = o
			removes = append(removes, &bindings.NotifyRequest{Type: bindings.NotifyType_REMOVE_DIR, Path: p})
			continue
		}
		real := filepath.Join(kd.ToSave, filepath.FromSlash(strings.TrimPrefix(p, "/")))
		info, err := os.Lstat(real)
		if o.Kind == offerDir {
			if err != nil || !info.IsDir() {
				continue // gone, or not a folder any more
			}
			keep[p] = o
			atime, btime := statTimes(info)
			mt := uint64(info.ModTime().UnixNano()) // #nosec G115 -- Unix nanoseconds fit
			reqs = append(reqs, &bindings.NotifyRequest{
				Type: bindings.NotifyType_ADD_DIR, Path: p,
				Attr: &bindings.Attr{Mode: uint32(info.Mode().Perm()) | 0o040000, AccessTime: atime,
					ModificationTime: mt, ChangeTime: mt, BirthTime: btime},
			})
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			continue // gone, or not a file any more
		}
		if o.Kind == offerEdited {
			if !kd.stillEditedHere(p) {
				continue // the friend's newer version took its place
			}
		} else {
			if _, err := os.Stat(filesystem.BitmapPath(real)); err == nil {
				continue // a cache copy of the friend's file, not this side's
			}
			if kd.friendAnnounced(p) {
				continue // the friend's file now
			}
		}
		keep[p] = o
		// A file the friend never heard of is a fresh create: the same name
		// made on the friend's side meanwhile ends as a conflict copy.
		base := int64(o.ModTime) // #nosec G115 -- Unix nanoseconds fit
		if o.Kind == offerNew {
			base = -1
		}
		atime, btime := statTimes(info)
		mt := uint64(info.ModTime().UnixNano()) // #nosec G115 -- Unix nanoseconds fit
		reqs = append(reqs, &bindings.NotifyRequest{
			Type:        bindings.NotifyType_ADD_FILE,
			Path:        p,
			BaseMtimeNs: base,
			Attr: &bindings.Attr{
				Mode:             uint32(info.Mode().Perm()) | 0o100000,
				Size:             info.Size(),
				AccessTime:       atime,
				ModificationTime: mt,
				ChangeTime:       mt,
				BirthTime:        btime,
			},
		})
	}
	kd.teleportOffers.replace(tag, keep)
	reqs = append(removes, reqs...)
	if len(reqs) == 0 {
		return 0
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
		batch := reqs[start:end]
		if _, err := kd.sendAnnounceBatch(ctx, logger, &bindings.BatchNotifyRequest{
			Notifications: batch,
			Seq:           seq,
			Timestamp:     uint64(time.Now().UnixNano()),
		}); err != nil {
			logger.Warn("Offering the earlier Teleport files again stopped", "sent", sent, "of", len(reqs), "error", err)
			break
		}
		kd.teleportSent.note(batch)
		kd.teleportOffers.note(tag, batch)
		sent = end
	}
	logger.Info("Offered the friend the Teleport files of earlier sessions again", "count", sent)
	return sent
}
