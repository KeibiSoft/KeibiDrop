//go:build darwin && cgo
// +build darwin,cgo

package fuse

import (
	"strings"
	"sync"
)

// rootID is the root's item ID, FSKit's FSItemIDRootDirectory.
const rootID = 2

// node is an item FSKit holds an FSItem for, or the ancestor of one: where it
// sits, so that its path can be built, and its open handle.
type node struct {
	parent   uint64
	name     string // "" once removed or replaced: the item has no path left
	live     bool   // FSKit holds its FSItem; false after reclaim
	children int    // nodes whose parent this one is
	isDir    bool
	fh       uint64 // open handle, ^0 when none
	modes    uint32 // FSVolumeOpenModes the handle serves
	list     []dirEntry
	verifier uint64
	size     int64 // a regular file's size in the last attributes the kernel got
}

// dirEntry is one entry of a directory listing kept between enumerate calls.
type dirEntry struct {
	name    string
	stat    Stat_t
	hasStat bool
}

type nameKey struct {
	parent uint64
	name   string
}

// nodes maps item IDs to nodes and (parent, name) to item IDs for the cgofuse
// API. Items are keyed by (parent, name) only: inode numbers need not be
// unique, and one FSKit item for two files would mix their cached pages.
type nodes struct {
	mu     sync.Mutex
	byID   map[uint64]*node
	byName map[nameKey]uint64
	next   uint64
}

func newNodes() *nodes {
	t := &nodes{byID: map[uint64]*node{}, byName: map[nameKey]uint64{}, next: rootID + 1}
	t.byID[rootID] = &node{parent: rootID, live: true, isDir: true, fh: ^uint64(0)}
	return t
}

// info returns an item's path ("" if it has none left), its open handle and
// whether it is a directory; ok is false for an unknown item.
func (t *nodes) info(id uint64) (path string, fh uint64, isDir, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := t.byID[id]
	if n == nil {
		return "", ^uint64(0), false, false
	}
	return t.pathLocked(id), n.fh, n.isDir, true
}

func (t *nodes) pathLocked(id uint64) string {
	if id == rootID {
		return "/"
	}
	var parts []string
	for id != rootID {
		n := t.byID[id]
		if n == nil || n.name == "" {
			return ""
		}
		parts = append(parts, n.name)
		id = n.parent
	}
	var b strings.Builder
	for i := len(parts) - 1; i >= 0; i-- {
		b.WriteByte('/')
		b.WriteString(parts[i])
	}
	return b.String()
}

// child returns the path of name in directory dir.
func (t *nodes) child(dir uint64, name string) (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.byID[dir] == nil {
		return "", false
	}
	p := t.pathLocked(dir)
	switch p {
	case "":
		return "", false
	case "/":
		return "/" + name, true
	}
	return p + "/" + name, true
}

// enter records that name in dir is live and returns its item ID: the item
// the name already has, else a new one.
func (t *nodes) enter(dir uint64, name string, isDir bool) uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	k := nameKey{dir, name}
	if id, ok := t.byName[k]; ok {
		n := t.byID[id]
		n.live, n.isDir = true, isDir
		return id
	}
	id := t.next
	t.next++
	t.byID[id] = &node{parent: dir, name: name, live: true, isDir: isDir, fh: ^uint64(0)}
	t.byName[k] = id
	if p := t.byID[dir]; p != nil {
		p.children++
	}
	return id
}

// detachLocked takes a node off its name; it keeps living while FSKit holds
// it, so that an open file can still be read.
func (t *nodes) detachLocked(id uint64) {
	n := t.byID[id]
	if n == nil || n.name == "" {
		return
	}
	delete(t.byName, nameKey{n.parent, n.name})
	if p := t.byID[n.parent]; p != nil && p.children > 0 {
		p.children--
	}
	parent := n.parent
	n.name, n.parent = "", 0
	t.freeLocked(id)
	t.freeLocked(parent)
}

// unlink forgets that name in dir leads to its item.
func (t *nodes) unlink(dir uint64, name string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if id, ok := t.byName[nameKey{dir, name}]; ok {
		t.detachLocked(id)
	}
}

// move renames (fromDir, from) to (toDir, to), replacing what was there.
func (t *nodes) move(fromDir uint64, from string, toDir uint64, to string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if old, ok := t.byName[nameKey{toDir, to}]; ok {
		t.detachLocked(old)
	}
	id, ok := t.byName[nameKey{fromDir, from}]
	if !ok {
		return
	}
	n := t.byID[id]
	delete(t.byName, nameKey{fromDir, from})
	if p := t.byID[fromDir]; p != nil && p.children > 0 {
		p.children--
	}
	n.parent, n.name = toDir, to
	t.byName[nameKey{toDir, to}] = id
	if p := t.byID[toDir]; p != nil {
		p.children++
	}
	t.freeLocked(fromDir)
}

// reclaim drops FSKit's hold on an item and returns its open handle, if any,
// for the caller to release.
func (t *nodes) reclaim(id uint64) (path string, fh uint64, isDir bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := t.byID[id]
	if n == nil || id == rootID {
		return "", ^uint64(0), false
	}
	path, fh, isDir = t.pathLocked(id), n.fh, n.isDir
	n.live, n.fh, n.modes, n.list = false, ^uint64(0), 0, nil
	t.freeLocked(id)
	return path, fh, isDir
}

// freeLocked deletes a node nobody needs any more, and then its ancestors.
func (t *nodes) freeLocked(id uint64) {
	for id != rootID && id != 0 {
		n := t.byID[id]
		if n == nil || n.live || n.children > 0 {
			return
		}
		delete(t.byID, id)
		if n.name == "" {
			return
		}
		delete(t.byName, nameKey{n.parent, n.name})
		p := t.byID[n.parent]
		if p == nil {
			return
		}
		if p.children > 0 {
			p.children--
		}
		id = n.parent
	}
}

// with runs f on a node under the lock.
func (t *nodes) with(id uint64, f func(n *node)) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := t.byID[id]
	if n == nil {
		return false
	}
	f(n)
	return true
}
