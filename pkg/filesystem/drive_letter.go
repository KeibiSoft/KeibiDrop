// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package filesystem

// driveInUse reports whether a drive letter (A to Z) is in use on this
// computer. It is a variable so that tests can set the drives in use.
var driveInUse = logicalDriveInUse

// FreeMountPoint returns the mount point for p. On Windows a drive in use ("T:"
// or `T:\`) becomes the next free one up to Z, then from D (never A to C). Any
// other p, or no free drive, returns p.
func FreeMountPoint(goos, p string) string {
	letter, rest, ok := splitDrive(goos, p)
	if !ok || !driveInUse(letter) {
		return p
	}
	for i := byte(1); i < 26; i++ {
		next := 'A' + (letter-'A'+i)%26
		if next < 'D' {
			continue
		}
		if !driveInUse(next) {
			return string(next) + rest
		}
	}
	return p
}

// splitDrive splits a Windows drive mount point ("T:", `T:\`, "t:/", or "T:."
// from filepath.Clean) into its upper-case letter and the rest after it.
func splitDrive(goos, p string) (byte, string, bool) {
	if goos != "windows" || len(p) < 2 || len(p) > 3 || p[1] != ':' {
		return 0, "", false
	}
	if len(p) == 3 && p[2] != '\\' && p[2] != '/' && p[2] != '.' {
		return 0, "", false
	}
	c := p[0]
	if c >= 'a' && c <= 'z' {
		c -= 'a' - 'A'
	}
	if c < 'A' || c > 'Z' {
		return 0, "", false
	}
	return c, p[1:], true
}
