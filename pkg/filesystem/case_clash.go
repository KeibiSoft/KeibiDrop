// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !android

package filesystem

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
)

// A save folder on Windows or a default macOS disk treats names that differ
// only by case as one, so two mount entries would share one disk copy. There a
// name enters the mount only when no entry differs from it by case alone.

// caseClaimHold is how long a claimed name counts as taken before its entry
// is in the maps. An entry point adds its entry within milliseconds.
const caseClaimHold = 5 * time.Second

// caseIndex maps each entry's folded path to its exact path, on the root. A
// lookup checks a hit against the maps, so a delete needs no hook.
type caseIndex struct {
	once  sync.Once
	folds bool

	// diskFolds is the probe's own answer, whatever a test forced with
	// setCaseFolds. On a disk that really ignores case, a name that one lstat
	// does not find exists in no case, so no folder read is needed for it.
	diskOnce  sync.Once
	diskFolds bool

	mu      sync.Mutex
	built   bool
	exact   map[string]string    // folded path -> exact path
	claimed map[string]time.Time // exact path -> when an entry point claimed it
	noted   map[string]bool      // names already reported, so a friend's edits of one do not repeat it
	onClash func(path, existing string)
}

// caseClashErr is the answer to a local create, mkdir or rename that
// clashes: the name exists in another case, or a parent folder in the path
// does not exist here (it exists in another case).
func caseClashErr(atLeaf bool) int {
	if atLeaf {
		return -winfuse.EEXIST
	}
	return -winfuse.ENOENT
}

func foldPath(p string) string { return strings.ToLower(p) }

// pathPrefixes returns "/a", "/a/b", "/a/b/c" for "/a/b/c".
func pathPrefixes(p string) []string {
	p = "/" + strings.Trim(filepath.ToSlash(p), "/")
	if p == "/" {
		return nil
	}
	var out []string
	for i := 1; i < len(p); i++ {
		if p[i] == '/' {
			out = append(out, p[:i])
		}
	}
	return append(out, p)
}

func (d *Dir) caseRoot() *Dir {
	if d.Root != nil {
		return d.Root
	}
	return d
}

// caseFolds reports whether the save folder folds case. It is probed once.
func (d *Dir) caseFolds() bool {
	r := d.caseRoot()
	r.caseIdx.once.Do(func() { r.caseIdx.folds = ProbeFoldsCase(r.LocalDownloadFolder) })
	return r.caseIdx.folds
}

// setCaseFolds fixes the answer of caseFolds, for tests.
func (d *Dir) setCaseFolds(v bool) {
	r := d.caseRoot()
	r.caseIdx.once.Do(func() {})
	r.caseIdx.folds = v
}

// SetCaseFolds fixes whether the save folder counts as one that ignores
// case, instead of the probe. Tests use it to run the same on every disk.
func (d *Dir) SetCaseFolds(v bool) { d.setCaseFolds(v) }

// SetOnCaseClash publishes a name that did not enter the mount because an
// entry differs from it only by case. Call it on the root.
func (d *Dir) SetOnCaseClash(fn func(path, existing string)) {
	r := d.caseRoot()
	r.caseIdx.mu.Lock()
	r.caseIdx.onClash = fn
	r.caseIdx.mu.Unlock()
}

// noteCaseClash logs and publishes a name that did not enter the mount, once
// per name.
func (d *Dir) noteCaseClash(path, existing string) {
	r := d.caseRoot()
	ci := &r.caseIdx
	ci.mu.Lock()
	if ci.noted == nil {
		ci.noted = make(map[string]bool)
	}
	first := !ci.noted[path]
	ci.noted[path] = true
	fn := ci.onClash
	ci.mu.Unlock()
	if !first {
		return
	}
	d.logger.Warn("Name not added: an entry differs from it only by case, and this disk ignores case",
		"path", path, "existing", existing)
	if fn != nil {
		fn(path, existing)
	}
}

// entryExistsLocked reports whether p is an entry of the mount. The caller
// holds the three map locks.
func (r *Dir) entryExistsLocked(p string) bool {
	if _, ok := r.AllFileMap[p]; ok {
		return true
	}
	if _, ok := r.AllDirMap[p]; ok {
		return true
	}
	_, ok := r.RemoteFiles[p]
	return ok
}

// buildCaseIndexLocked fills the index from the maps once. The caller holds
// the map locks and caseIdx.mu.
func (r *Dir) buildCaseIndexLocked() {
	ci := &r.caseIdx
	if ci.built {
		return
	}
	ci.built = true
	ci.exact = make(map[string]string)
	ci.claimed = make(map[string]time.Time)
	add := func(p string) {
		for _, x := range pathPrefixes(p) {
			if _, ok := ci.exact[foldPath(x)]; !ok {
				ci.exact[foldPath(x)] = x
			}
		}
	}
	for p := range r.AllDirMap {
		add(p)
	}
	for p := range r.AllFileMap {
		add(p)
	}
	for p := range r.RemoteFiles {
		add(p)
	}
}

// otherLocked returns the exact path of an entry that folds onto p but is not
// p, or "". A stale hit (an entry gone from the maps and no longer claimed) is
// dropped. The caller holds the map locks and caseIdx.mu.
func (r *Dir) otherLocked(p, except string, now time.Time) string {
	ci := &r.caseIdx
	f := foldPath(p)
	e, ok := ci.exact[f]
	if !ok || e == p || (except != "" && (e == except || strings.HasPrefix(e, except+"/"))) {
		return ""
	}
	if r.entryExistsLocked(e) || now.Sub(ci.claimed[e]) < caseClaimHold {
		return e
	}
	delete(ci.exact, f)
	delete(ci.claimed, e)
	return ""
}

// diskOtherLocked looks for a disk entry that folds onto one of prefixes under
// another exact name: a local entry the maps lack yet. The caller holds the map
// locks and caseIdx.mu.
func (r *Dir) diskOtherLocked(prefixes []string, except string) (string, bool) {
	r.caseIdx.diskOnce.Do(func() { r.caseIdx.diskFolds = ProbeFoldsCase(r.LocalDownloadFolder) })
	for i, p := range prefixes {
		if e, ok := r.caseIdx.exact[foldPath(p)]; ok && e == p {
			continue
		}
		full := filepath.Join(r.LocalDownloadFolder, filepath.FromSlash(p))
		if r.caseIdx.diskFolds {
			// The common miss (an app probing a name that is not there, as
			// Finder does for every file) costs one lstat, not a folder read.
			if _, err := os.Lstat(full); err != nil {
				continue
			}
		}
		name, ok := diskExactName(full)
		if !ok {
			continue
		}
		if name == filepath.Base(p) {
			r.caseIdx.exact[foldPath(p)] = p // the disk confirms the case: no lookup next time
			continue
		}
		other := filepath.ToSlash(filepath.Join(filepath.Dir(p), name))
		if except != "" && (other == except || strings.HasPrefix(except, other+"/") || strings.HasPrefix(other, except+"/")) {
			continue
		}
		return other, i == len(prefixes)-1
	}
	return "", false
}

// caseClash returns the exact path of an entry that differs from path, or a
// parent, only by case, and whether it is path itself; except does not count.
// With no clash the name is claimed. A disk that keeps case returns "".
func (d *Dir) caseClash(path, except string) (string, bool) {
	if !d.caseFolds() {
		return "", false
	}
	r := d.caseRoot()
	prefixes := pathPrefixes(path)
	if len(prefixes) == 0 {
		return "", false
	}
	r.RemoteFilesLock.RLock()
	defer r.RemoteFilesLock.RUnlock()
	r.Adm.RLock()
	defer r.Adm.RUnlock()
	r.AfmLock.RLock()
	defer r.AfmLock.RUnlock()
	ci := &r.caseIdx
	ci.mu.Lock()
	defer ci.mu.Unlock()
	r.buildCaseIndexLocked()
	now := time.Now()
	for i, p := range prefixes {
		if e := r.otherLocked(p, except, now); e != "" {
			return e, i == len(prefixes)-1
		}
	}
	if e, leaf := r.diskOtherLocked(prefixes, except); e != "" {
		return e, leaf
	}
	for _, p := range prefixes {
		ci.exact[foldPath(p)] = p
	}
	ci.claimed[prefixes[len(prefixes)-1]] = now
	return "", false
}

// caseUnclaim ends the claim that caseClash made for path. An entry point
// calls it when it returns: from then on the maps say whether the name is
// taken, so a delete frees it at once.
func (d *Dir) caseUnclaim(path string) {
	prefixes := pathPrefixes(path)
	if len(prefixes) == 0 {
		return
	}
	r := d.caseRoot()
	r.caseIdx.mu.Lock()
	delete(r.caseIdx.claimed, prefixes[len(prefixes)-1])
	r.caseIdx.mu.Unlock()
}

// caseRenamed follows a rename that succeeded. A folder rename moves every
// path under it, so the index is built again from the maps at the next check.
// A file rename needs nothing: its new name was claimed.
func (d *Dir) caseRenamed(newPath string) {
	if !d.caseFolds() {
		return
	}
	r := d.caseRoot()
	r.Adm.RLock()
	_, isDir := r.AllDirMap[newPath]
	r.Adm.RUnlock()
	if !isDir {
		return
	}
	r.caseIdx.mu.Lock()
	r.caseIdx.built = false
	r.caseIdx.mu.Unlock()
}

// CaseRenamed is caseRenamed for the service.
func (d *Dir) CaseRenamed(newPath string) { d.caseRenamed(newPath) }

// CaseClash is caseClash for the service, which applies a friend's rename
// itself. It returns "" when newPath may take the place of oldPath; the
// caller then calls CaseUnclaim when the rename is done.
func (d *Dir) CaseClash(newPath, oldPath string) string {
	e, _ := d.caseClash(newPath, oldPath)
	if e != "" {
		d.noteCaseClash(newPath, e)
	}
	return e
}

// CaseUnclaim is caseUnclaim for the service.
func (d *Dir) CaseUnclaim(path string) { d.caseUnclaim(path) }

// caseAliasLocked reports whether path is not an entry but folds onto one, in
// the index or on the disk. The caller holds the map locks.
func (r *Dir) caseAliasLocked(path string) bool {
	if r.entryExistsLocked(path) {
		return false
	}
	prefixes := pathPrefixes(path)
	if len(prefixes) == 0 {
		return false
	}
	ci := &r.caseIdx
	ci.mu.Lock()
	defer ci.mu.Unlock()
	r.buildCaseIndexLocked()
	now := time.Now()
	for _, p := range prefixes {
		if r.otherLocked(p, "", now) != "" {
			return true
		}
	}
	e, _ := r.diskOtherLocked(prefixes, "")
	return e != ""
}

// caseAlias is caseAliasLocked for a caller that holds no map lock.
func (d *Dir) caseAlias(path string) bool {
	if !d.caseFolds() {
		return false
	}
	r := d.caseRoot()
	r.RemoteFilesLock.RLock()
	defer r.RemoteFilesLock.RUnlock()
	r.Adm.RLock()
	defer r.Adm.RUnlock()
	r.AfmLock.RLock()
	defer r.AfmLock.RUnlock()
	return r.caseAliasLocked(path)
}

// CaseAlias is caseAlias for the service: a friend's delete or rename of a
// name that is not an entry here must not reach the entry that it folds onto.
func (d *Dir) CaseAlias(path string) bool { return d.caseAlias(path) }
