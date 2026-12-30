// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"github.com/KeibiSoft/KeibiDrop/internal/seam"
	"os"
	"path/filepath"
	"sync"

	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
)

// foldsCaseDirs caches, per folder, whether it ignores case (Windows, a
// default macOS disk, Android shared storage). foldsCaseDir is a variable so
// tests can force the answer and run the same on every disk.
var (
	foldsCaseDirs sync.Map // dir -> bool
	foldsCaseDir  = seam.New(func(dir string) bool {
		if v, ok := foldsCaseDirs.Load(dir); ok {
			return v.(bool)
		}
		v := filesystem.ProbeFoldsCase(dir)
		foldsCaseDirs.Store(dir, v)
		return v
	})
)

// sameExactName reports whether p, if it exists, has on the disk the name p
// gives it. On a folder that ignores case, p can name a file of another
// case: Asd.txt for asd.txt.
func sameExactName(p string) bool {
	if !foldsCaseDir.Load()(filepath.Dir(p)) {
		return true
	}
	name, ok := filesystem.DiskExactName(p)
	return !ok || name == filepath.Base(p)
}

// caseFreeTarget returns p, or, when p's folder ignores case and holds a file
// whose name differs from p's only by case, the first free "name (n).ext"
// there and true. A pull never resumes into, or truncates, another file.
func caseFreeTarget(p string) (string, bool) {
	if sameExactName(p) {
		return p, false
	}
	dir := filepath.Dir(p)
	return filepath.Join(dir, uniqueName(filepath.Base(p), func(n string) bool {
		if _, err := os.Lstat(filepath.Join(dir, n)); err == nil {
			return true
		}
		// On a disk that keeps case (a forced test), a folded name is taken
		// too.
		name, ok := filesystem.DiskExactName(filepath.Join(dir, n))
		return ok && name != n
	})), true
}
