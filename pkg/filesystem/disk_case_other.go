// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !windows

package filesystem

import (
	"os"
	"path/filepath"
	"strings"
)

// readCaseDir reads a folder for diskExactName: a variable, so a test can
// count the reads.
var readCaseDir = os.ReadDir

// diskExactName returns the name that the disk keeps for the last element of
// full, in the case the disk keeps, and whether it exists. It reads the
// folder, so it also finds a name of another case on a disk that keeps case.
func diskExactName(full string) (string, bool) {
	base := filepath.Base(full)
	entries, err := readCaseDir(filepath.Dir(full))
	if err != nil {
		return "", false
	}
	for _, e := range entries {
		if e.Name() == base {
			return base, true
		}
	}
	for _, e := range entries {
		if strings.EqualFold(e.Name(), base) {
			return e.Name(), true
		}
	}
	return "", false
}
