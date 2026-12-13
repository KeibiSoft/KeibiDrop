// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package filesystem

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// ProbeFoldsCase reports whether dir treats names that differ only by case as
// one: it makes a hidden empty file, looks it up in upper case and removes it.
// An unwritable folder folds on Windows, macOS and Android.
func ProbeFoldsCase(dir string) bool {
	f, err := os.CreateTemp(dir, ".kd-case-probe-")
	if err != nil {
		return runtime.GOOS == "windows" || runtime.GOOS == "darwin" || runtime.GOOS == "android"
	}
	name := f.Name()
	_ = f.Close()
	defer func() { _ = os.Remove(name) }()
	_, err = os.Lstat(filepath.Join(filepath.Dir(name), strings.ToUpper(filepath.Base(name))))
	return err == nil
}

// DiskExactName returns the name that the disk keeps for the last element of
// full, in the case the disk keeps, and whether it exists. On a disk that
// ignores case, full may name a file of another case.
func DiskExactName(full string) (string, bool) {
	return diskExactName(full)
}
