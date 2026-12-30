//go:build !android

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: The one rule for a version that the friend announces under a name this
// ABOUTME: side holds: which of the two takes the name, and is the other kept.

package filesystem

import (
	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
)

// versionVerdict is the outcome of judge.
type versionVerdict struct {
	held     int64 // the stamp of the version held here
	own      bool  // this side wrote that version
	wins     bool  // the friend's version takes the name
	conflict bool  // it never saw the version it replaces, which is kept as a conflict copy
}

// judge weighs a version of the friend's, with its stamp and its declared base
// (NotifyRequest.base_mtime_ns), against what f holds. The newer stamp wins. An
// exact tie with a write of this side goes to the higher fingerprint, the same
// winner on both devices. A tie with the friend's own stamp is a redelivery, and
// so is one with a write that the friend has seen: this side's version, sent back.
func (d *Dir) judge(f *File, incoming, base int64) versionVerdict {
	f.metaMu.RLock()
	var disk int64
	if f.stat != nil {
		disk = f.stat.Mtim.Sec*1e9 + f.stat.Mtim.Nsec
	}
	v := versionVerdict{held: f.RemoteMtimeNs, own: f.LocalNewer}
	announced := f.LastAnnouncedMtimeNs
	f.metaMu.RUnlock()
	// The friend's watermark, not the time on the disk: a local truncate and
	// Getattr write local time there and made the friend's updates look stale
	// (pijul opens the source pristine read-write and truncates it). Only a real
	// write of this side sets LocalNewer.
	if v.held == 0 || v.own && disk > v.held {
		v.held = disk
	}
	// A base older than the held version never saw it. Base 0 says nothing, and
	// then this side knows only whether it ever told the friend of its version.
	unseen := base != 0 && base < v.held || base == 0 && announced < v.held
	v.wins = incoming > v.held ||
		incoming == v.held && incoming > 0 && v.own && unseen && d.Root != nil && d.Root.TieBreakPeerWins.Load()
	v.conflict = v.wins && v.own && unseen
	return v
}

// ownFileAt reports that the file at real is this side's: nothing marks it as a
// copy of a friend's. A program that was killed right after an open can leave a
// copy without its mark; that one has holes where no part landed.
func ownFileAt(real string) (stgo winfuse.Stat_t, own bool) {
	stgo, err := platLstat(real)
	if err != nil || stgo.Mode&winfuse.S_IFMT != winfuse.S_IFREG || stgo.Size <= 0 {
		return stgo, false
	}
	return stgo, !hasHoles(real, stgo.Size)
}
