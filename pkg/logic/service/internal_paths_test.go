// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package service

import "testing"

// Trash folders and everything under them are internal, in both directions.
func TestIsInternalPath_OSTrash(t *testing.T) {
	for _, p := range []string{"/.Trashes", "/.Trashes/501/a.png", ".Trash-1000/files/x", "$RECYCLE.BIN/x", "/x.png.kdbitmap", "/.DS_Store"} {
		if !IsInternalPath(p) {
			t.Errorf("IsInternalPath(%q) = false, want true", p)
		}
	}
	for _, p := range []string{"/a.png", "/docs/notes.txt", "/.git/config", "Trashes.txt"} {
		if IsInternalPath(p) {
			t.Errorf("IsInternalPath(%q) = true, want false", p)
		}
	}
}

// SQLite's WAL index means something only on the host that wrote it and never
// syncs. The database and its -wal do.
func TestIsInternalPath_SQLiteWALIndexIsHostLocal(t *testing.T) {
	for p, want := range map[string]bool{
		"/books/ledger.db-shm":    true,
		"books/ledger.db-shm":     true,
		"/books/ledger.db-wal":    false,
		"/books/ledger.db":        false,
		"/notes/my-shm-notes.txt": false,
	} {
		if got := IsInternalPath(p); got != want {
			t.Errorf("IsInternalPath(%q) = %v, want %v", p, got, want)
		}
	}
}
