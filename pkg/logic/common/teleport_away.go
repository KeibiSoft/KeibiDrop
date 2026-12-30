// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: Changes made in the Teleport folder while no session runs are kept for
// ABOUTME: the friend of the last session and offered at the next session with it.

package common

import (
	"strings"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
)

// awayFriend returns the fingerprint of the friend a change made with no
// session is kept for: the friend of the last session, else the saved device
// this one connects to by itself. "" when there is neither.
func (kd *KeibiDrop) awayFriend() string {
	if fp, _ := kd.lastFriend.Load().(string); fp != "" {
		return fp
	}
	if kd.AutoConnectPeer != "" && kd.AddressBook != nil {
		if fp, err := kd.ResolveContact(kd.AutoConnectPeer); err == nil {
			return fp
		}
	}
	return ""
}

// noteWhileAway keeps a change of the Teleport folder that no session could
// carry, for the friend of the last session: the next session with that friend
// offers it (reofferTeleport). Before, the change was dropped, and a file saved
// while the friend's Mac slept never reached it (2026-12-13).
func (kd *KeibiDrop) noteWhileAway(event types.FileEvent) {
	req := &bindings.NotifyRequest{
		Type:        bindings.NotifyType(event.Action), // #nosec G115 -- action values are small enums
		Path:        event.Path,
		OldPath:     event.OldPath,
		BaseMtimeNs: event.BaseMtimeNs,
	}
	if event.Attr != nil {
		req.Attr = &bindings.Attr{Mode: event.Attr.Mode, Size: event.Attr.Size, ModificationTime: event.Attr.ModificationTime}
	}
	kd.keepForFriend(kd.awayFriend(), req)
}

// keepForFriend keeps a change of the Teleport folder that did not reach the
// friend fp, for the next session with that friend.
func (kd *KeibiDrop) keepForFriend(fp string, req *bindings.NotifyRequest) {
	tag, ok := kd.teleportOfferTag(fp)
	if !ok {
		return
	}
	kd.mu.Lock()
	fs := kd.FS
	kd.mu.Unlock()
	switch req.Type &^ (markFresh | markUnsent) {
	case bindings.NotifyType_ADD_FILE, bindings.NotifyType_EDIT_FILE:
		// A base counts for a file the friend announced: the next offer is an
		// edit of that version. Any other file is a new one to the friend. The
		// folder keeps the friend's files after the session, the tracker not.
		if fs == nil || fs.Root() == nil || !fs.Root().FriendAnnounced(req.Path) {
			req.BaseMtimeNs = 0
		}
	case bindings.NotifyType_REMOVE_FILE:
		// The size of the version removed, for the guard at the next session.
		if fs != nil && fs.Root() != nil {
			if _, size, ok := fs.Root().RemovedHere(req.Path); ok {
				req.Attr = &bindings.Attr{Size: size}
			}
		}
	}
	kd.teleportOffers.noteAway(tag, req)
}

// stillEditedHere reports that path holds this side's edit: no newer version of
// the friend's took its place since. A file no entry knows is as the edit left it.
func (kd *KeibiDrop) stillEditedHere(path string) bool {
	kd.mu.Lock()
	fs := kd.FS
	kd.mu.Unlock()
	if fs == nil || fs.Root() == nil {
		return false
	}
	known, local := fs.Root().LocalAuthority(path)
	return !known || local
}

// restoreAwayEdits marks the friend's files that this side edited while the
// friend was away, before the friend's first announce is judged: a restart or a
// session with another friend keeps the bytes and forgets whose they are, and the
// friend's own newer version would replace the edit without a trace.
func (kd *KeibiDrop) restoreAwayEdits(fp string) {
	tag, ok := kd.teleportOfferTag(fp)
	kd.mu.Lock()
	fs := kd.FS
	kd.mu.Unlock()
	if !ok || fs == nil || fs.Root() == nil {
		return
	}
	for p, o := range kd.teleportOffers.forFriend(tag) {
		if o.Kind == offerEdited {
			fs.Root().MarkEditedHere(p, int64(o.ModTime)) // #nosec G115 -- Unix nanoseconds fit
		}
	}
}

// guardRemovedWhileAway makes a friend's offer of the version removed here a
// late one while the next session tells the friend of the remove.
func (kd *KeibiDrop) guardRemovedWhileAway(path string, version, size int64) {
	kd.mu.Lock()
	fs := kd.FS
	kd.mu.Unlock()
	if fs != nil && fs.Root() != nil {
		fs.Root().NoteRemovedWhileAway(path, version, size)
	}
}

// noteAway applies a change that did not go out to the friend with tag. A
// new file is one the friend never heard of; an edit of a file the friend
// heard keeps the stamp it heard, the base of the next offer; a remove of a
// version the friend holds becomes a remove to send; a rename of a file of
// this side is a remove of the old name and a new file. A rename of a file of
// the friend's is not carried: this side may hold none of its bytes, and a
// remove of the old name would take the friend's only copy.
func (o *teleportOffers) noteAway(tag [16]byte, req *bindings.NotifyRequest) {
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
	switch req.Type &^ (markFresh | markUnsent) {
	case bindings.NotifyType_ADD_FILE, bindings.NotifyType_EDIT_FILE:
		cur, ok := m[req.Path]
		switch {
		case ok && cur.Kind == offerEdited:
			// The friend still holds the version the first edit started from.
		case req.BaseMtimeNs > 0:
			// The friend's file, edited here. It was left out as a copy of the
			// friend's: the edit stayed on this side for good (2026-12-29).
			m[req.Path] = teleportOffer{Size: uint64(max(req.GetAttr().GetSize(), 0)), // #nosec G115 -- a size is never negative
				ModTime: uint64(req.BaseMtimeNs), Kind: offerEdited} // #nosec G115 -- Unix nanoseconds fit
		case ok && cur.Kind == offerFile:
			// The next offer sends the file as it is then, on the stamp heard.
		case ok && cur.Kind == offerGone:
			m[req.Path] = teleportOffer{Size: cur.Size, ModTime: cur.ModTime} // it replaces the version the friend holds
		default:
			m[req.Path] = newOffer(req)
		}
	case bindings.NotifyType_ADD_DIR:
		if cur, ok := m[req.Path]; !ok || cur.Kind == offerGoneDir {
			m[req.Path] = teleportOffer{Kind: offerDir}
		}
	case bindings.NotifyType_REMOVE_FILE:
		cur, ok := m[req.Path]
		switch {
		case ok && cur.Kind == offerNew:
			delete(m, req.Path) // the friend never heard of it
		case ok && (cur.Kind == offerFile || cur.Kind == offerEdited):
			m[req.Path] = teleportOffer{Size: cur.Size, ModTime: cur.ModTime, Kind: offerGone}
		case !ok && req.BaseMtimeNs > 0:
			// The friend's file, removed here: the friend holds the version removed.
			m[req.Path] = teleportOffer{Size: uint64(max(req.GetAttr().GetSize(), 0)), // #nosec G115 -- a size is never negative
				ModTime: uint64(req.BaseMtimeNs), Kind: offerGone} // #nosec G115 -- Unix nanoseconds fit
		}
	case bindings.NotifyType_REMOVE_DIR:
		m[strings.TrimSuffix(req.Path, "/")] = teleportOffer{Kind: offerGoneDir}
	case bindings.NotifyType_RENAME_FILE, bindings.NotifyType_RENAME_DIR:
		isDir := req.Type == bindings.NotifyType_RENAME_DIR ||
			(req.Attr != nil && req.Attr.Mode&posixTypeMask == posixDir)
		moveAway(m, req.OldPath, req.Path, req)
		if isDir {
			from := strings.TrimSuffix(req.OldPath, "/") + "/"
			to := strings.TrimSuffix(req.Path, "/") + "/"
			var under []string
			for p := range m {
				if strings.HasPrefix(p, from) {
					under = append(under, p)
				}
			}
			for _, p := range under {
				moveAway(m, p, to+strings.TrimPrefix(p, from), nil)
			}
		}
	}
	o.saveLaterLocked()
}

// newOffer is the offer of a file the friend never heard of.
func newOffer(req *bindings.NotifyRequest) teleportOffer {
	return teleportOffer{
		Size:    uint64(max(req.GetAttr().GetSize(), 0)), // #nosec G115 -- a size is never negative
		ModTime: req.GetAttr().GetModificationTime(),
		Kind:    offerNew,
	}
}

// moveAway moves the offer at from to to for a rename made with no session.
// Only this side's offers move; a version the friend holds stays behind as a
// remove. req gives the new file's attributes, nil for a file under a folder.
func moveAway(m map[string]teleportOffer, from, to string, req *bindings.NotifyRequest) {
	cur, ok := m[from]
	if !ok || cur.Kind == offerGone || cur.Kind == offerGoneDir {
		return
	}
	delete(m, from)
	switch cur.Kind {
	case offerFile, offerEdited:
		m[from] = teleportOffer{Size: cur.Size, ModTime: cur.ModTime, Kind: offerGone}
	case offerDir:
		m[from] = teleportOffer{Kind: offerGoneDir}
	}
	switch {
	case cur.Kind == offerDir:
		m[to] = teleportOffer{Kind: offerDir}
	case req != nil && req.Attr != nil:
		m[to] = newOffer(req)
	default:
		m[to] = teleportOffer{Size: cur.Size, ModTime: cur.ModTime, Kind: offerNew}
	}
}
