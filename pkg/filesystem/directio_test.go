// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !android

package filesystem

import (
	"runtime"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
)

// A file an app maps MAP_SHARED keeps the page cache: a direct_io map raises
// SIGBUS on macOS, and SQLite's WAL index is one. The WAL file and the database
// keep direct_io.
func TestShouldUseDirectIo_MappedFilesKeepThePageCache(t *testing.T) {
	type directCase struct {
		path  string
		flags int
		want  bool
	}
	cases := []directCase{
		{"/books/ledger.db-shm", winfuse.O_RDWR, false},
		{"/books/ledger.db-wal", winfuse.O_RDWR, true},
		{"/books/ledger.db", winfuse.O_RDWR, true},
		{"/repo/.git/index", winfuse.O_RDWR, false},
		{"/photos/a.HEIC", winfuse.O_RDWR, false},
		{"/notes/todo.txt", winfuse.O_WRONLY, true},
	}
	testkit.RunTable(t, cases, func(c directCase) string { return c.path },
		func(t *testing.T, c directCase) error {
			if got := shouldUseDirectIo(c.path, c.flags); got != c.want {
				t.Errorf("shouldUseDirectIo(%q, %#o) = %v, want %v", c.path, c.flags, got, c.want)
			}
			return nil
		})
	// Read-only opens keep the page cache, except on Windows (WinFsp would
	// serve stale bytes after a remote update).
	if got, want := shouldUseDirectIo("/notes/todo.txt", winfuse.O_RDONLY), runtime.GOOS == "windows"; got != want {
		t.Errorf("read-only open: direct_io %v, want %v on %s", got, want, runtime.GOOS)
	}
}
