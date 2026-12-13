// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The daemon socket lives where only this user can reach it.
func TestEnsurePrivateDir_MakesClosesAndRefuses(t *testing.T) {
	base := t.TempDir()

	fresh := filepath.Join(base, "fresh")
	if err := ensurePrivateDir(fresh); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(fresh); fi.Mode().Perm() != 0o700 {
		t.Fatalf("a new folder has mode %v, want 0700", fi.Mode().Perm())
	}

	open := filepath.Join(base, "open")
	if err := os.Mkdir(open, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o777); err != nil { // the umask may have trimmed the Mkdir mode
		t.Fatal(err)
	}
	if err := ensurePrivateDir(open); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(open); fi.Mode().Perm() != 0o700 {
		t.Fatalf("an open folder of ours stays %v, want 0700", fi.Mode().Perm())
	}

	link := filepath.Join(base, "link")
	if err := os.Symlink(fresh, link); err != nil {
		t.Fatal(err)
	}
	if err := ensurePrivateDir(link); err == nil {
		t.Fatal("a symbolic link was accepted as the socket folder")
	}

	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ensurePrivateDir(file); err == nil {
		t.Fatal("a plain file was accepted as the socket folder")
	}
}

func TestSocketPath_EnvWinsAndLinuxUsesAPrivateFolder(t *testing.T) {
	t.Setenv("KD_SOCKET", "/somewhere/kd.sock")
	if p, err := socketPath(); err != nil || p != "/somewhere/kd.sock" {
		t.Fatalf("KD_SOCKET: %q, %v", p, err)
	}
	t.Setenv("KD_SOCKET", "")
	if !sharedTempDir() {
		p, err := socketPath()
		if err != nil || p != filepath.Join(os.TempDir(), "kd.sock") {
			t.Fatalf("private temp OS: %q, %v", p, err)
		}
		return
	}
	xdg := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", xdg)
	p, err := socketPath()
	if err != nil || p != filepath.Join(xdg, "keibidrop", "kd.sock") {
		t.Fatalf("XDG_RUNTIME_DIR: %q, %v", p, err)
	}
	t.Setenv("XDG_RUNTIME_DIR", "")
	tmp := t.TempDir() // os.TempDir reads TMPDIR: the test never touches the real /tmp
	t.Setenv("TMPDIR", tmp)
	p, err = socketPath()
	if err != nil || !strings.Contains(p, "keibidrop-") || filepath.Dir(filepath.Dir(p)) != filepath.Clean(tmp) {
		t.Fatalf("no XDG_RUNTIME_DIR: %q, %v", p, err)
	}
}
