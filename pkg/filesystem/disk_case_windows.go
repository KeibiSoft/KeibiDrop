// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build windows

package filesystem

import (
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// findFirstFile is windows.FindFirstFile: a variable, so a test can count the
// lookups.
var findFirstFile = windows.FindFirstFile

// diskExactName returns the name that the disk keeps for the last element of
// full, in the case the disk keeps, and whether it exists.
func diskExactName(full string) (string, bool) {
	if strings.ContainsAny(filepath.Base(full), "*?") {
		return "", false // FindFirstFile reads these as wildcards; NTFS refuses them in names
	}
	p, err := windows.UTF16PtrFromString(full)
	if err != nil {
		return "", false
	}
	var fd windows.Win32finddata
	h, err := findFirstFile(p, &fd)
	if err != nil {
		return "", false
	}
	_ = windows.FindClose(h)
	return windows.UTF16ToString(fd.FileName[:]), true
}
