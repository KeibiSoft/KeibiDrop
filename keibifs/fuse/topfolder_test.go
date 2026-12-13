//go:build cgo || windows || !(linux || darwin)
// +build cgo windows !linux,!darwin

/*
 * topfolder_test.go
 *
 * Copyright 2026 KeibiSoft S.R.L.
 * SPDX-License-Identifier: AGPL-3.0-only
 */

package fuse

import (
	"fmt"
	"reflect"
	"testing"
)

// recFS records every call that reaches it, with the path it got.
type recFS struct {
	FileSystemBase
	calls   []string
	rootIno uint64
}

func (r *recFS) rec(f string, a ...interface{}) { r.calls = append(r.calls, fmt.Sprintf(f, a...)) }

func (r *recFS) Getattr(path string, st *Stat_t, fh uint64) int {
	r.rec("Getattr %s", path)
	if path == "/" {
		*st = Stat_t{Mode: S_IFDIR | 0o755, Nlink: 2, Ino: r.rootIno, Uid: 501, Gid: 20}
		return 0
	}
	*st = Stat_t{Mode: S_IFREG | 0o644, Nlink: 1, Ino: 77, Size: 5}
	return 0
}
func (r *recFS) Statfs(path string, st *Statfs_t) int { r.rec("Statfs %s", path); return 0 }
func (r *recFS) Mknod(path string, mode uint32, dev uint64) int {
	r.rec("Mknod %s", path)
	return 0
}
func (r *recFS) Mkdir(path string, mode uint32) int    { r.rec("Mkdir %s", path); return 0 }
func (r *recFS) Unlink(path string) int                { r.rec("Unlink %s", path); return 0 }
func (r *recFS) Rmdir(path string) int                 { r.rec("Rmdir %s", path); return 0 }
func (r *recFS) Link(o, n string) int                  { r.rec("Link %s %s", o, n); return 0 }
func (r *recFS) Symlink(t, n string) int               { r.rec("Symlink %s %s", t, n); return 0 }
func (r *recFS) Rename(o, n string) int                { r.rec("Rename %s %s", o, n); return 0 }
func (r *recFS) Chmod(path string, mode uint32) int    { r.rec("Chmod %s", path); return 0 }
func (r *recFS) Chown(path string, u, g uint32) int    { r.rec("Chown %s", path); return 0 }
func (r *recFS) Utimens(path string, t []Timespec) int { r.rec("Utimens %s", path); return 0 }
func (r *recFS) Truncate(path string, size int64, fh uint64) int {
	r.rec("Truncate %s", path)
	return 0
}
func (r *recFS) Create(path string, flags int, mode uint32) (int, uint64) {
	r.rec("Create %s", path)
	return 0, 1
}
func (r *recFS) Open(path string, flags int) (int, uint64) { r.rec("Open %s", path); return 0, 1 }
func (r *recFS) Opendir(path string) (int, uint64)         { r.rec("Opendir %s", path); return 0, 2 }
func (r *recFS) Readdir(path string, fill func(string, *Stat_t, int64) bool, ofst int64, fh uint64) int {
	r.rec("Readdir %s", path)
	return 0
}
func (r *recFS) Setxattr(path, name string, value []byte, flags int) int {
	r.rec("Setxattr %s", path)
	return 0
}
func (r *recFS) Removexattr(path, name string) int { r.rec("Removexattr %s", path); return 0 }

// recFSEx is recFS with FileSystemOpenEx, as KeibiDrop's file system has.
type recFSEx struct{ recFS }

func (r *recFSEx) CreateEx(path string, mode uint32, fi *FileInfo_t) int {
	r.rec("CreateEx %s", path)
	return 0
}
func (r *recFSEx) OpenEx(path string, fi *FileInfo_t) int { r.rec("OpenEx %s", path); return 0 }

func TestTopFolder_PathMapping(t *testing.T) {
	cases := []struct {
		path, inner string
		ok, fold    bool
	}{
		{"/", "", false, false},
		{"/Teleport", "/", true, false},
		{"/Teleport/a", "/a", true, false},
		{"/Teleport/a/b c", "/a/b c", true, false},
		{"/Teleport/", "/", true, false},
		{"/Teleportx", "", false, false},
		{"/Telepor", "", false, false},
		{"/other", "", false, false},
		{"/other/Teleport", "", false, false},
		{"/teleport/a", "", false, false},
		{"/teleport/a", "/a", true, true},
		{"/TELEPORT", "/", true, true},
	}
	for _, c := range cases {
		w := newTopFolderFS(&recFS{}, "Teleport", c.fold).(*topFolderFS)
		got, ok := w.inner(c.path)
		if got != c.inner || ok != c.ok {
			t.Errorf("inner(%q) fold=%v = %q, %v; want %q, %v", c.path, c.fold, got, ok, c.inner, c.ok)
		}
	}
}

func TestTopFolder_RootRefusesChanges(t *testing.T) {
	r := &recFS{}
	w := newTopFolderFS(r, "Teleport", false)
	fh := ^uint64(0)
	checks := []struct {
		what string
		rc   int
		want int
	}{
		{"mkdir /x", w.Mkdir("/x", 0o755), -EPERM},
		{"mkdir /Teleport", w.Mkdir("/Teleport", 0o755), -EPERM},
		{"mknod /x", w.Mknod("/x", S_IFREG|0o644, 0), -EPERM},
		{"create /x", func() int { rc, _ := w.Create("/x", 0, 0o644); return rc }(), -EPERM},
		{"symlink -> /x", w.Symlink("/Teleport/a", "/x"), -EPERM},
		{"link to /x", w.Link("/Teleport/a", "/x"), -EPERM},
		{"link from /x", w.Link("/x", "/Teleport/a"), -EPERM},
		{"unlink /Teleport", w.Unlink("/Teleport"), -EPERM},
		{"unlink /x", w.Unlink("/x"), -EPERM},
		{"rmdir /Teleport", w.Rmdir("/Teleport"), -EPERM},
		{"rename into the root", w.Rename("/Teleport/a", "/a"), -EPERM},
		{"rename out of the root", w.Rename("/a", "/Teleport/a"), -EPERM},
		{"rename the top folder", w.Rename("/Teleport", "/Other"), -EPERM},
		{"chmod /", w.Chmod("/", 0o777), -EPERM},
		{"chown /", w.Chown("/", 0, 0), -EPERM},
		{"utimens /", w.Utimens("/", nil), -EPERM},
		{"truncate /", w.Truncate("/", 0, fh), -EPERM},
		{"setxattr /", w.Setxattr("/", "n", nil, 0), -EPERM},
		{"removexattr /", w.Removexattr("/", "n"), -EPERM},
		{"getattr /x", w.Getattr("/x", &Stat_t{}, fh), -ENOENT},
		{"mkdir /x/y", w.Mkdir("/x/y", 0o755), -ENOENT},
		{"chmod /x", w.Chmod("/x", 0o777), -ENOENT},
		{"access / for write", w.Access("/", W_OK), -EACCES},
		{"access / for read", w.Access("/", R_OK|X_OK), 0},
	}
	for _, c := range checks {
		if c.rc != c.want {
			t.Errorf("%s = %d; want %d", c.what, c.rc, c.want)
		}
	}
	for _, call := range r.calls {
		if call != "Getattr /" { // only the root's own attributes come from the file system
			t.Errorf("a refused call reached the file system: %s", call)
		}
	}
}

func TestTopFolder_RootListsOnlyTheTopFolder(t *testing.T) {
	for _, rootIno := range []uint64{2, 99} {
		w := newTopFolderFS(&recFS{rootIno: rootIno}, "Teleport", false)
		var st Stat_t
		if rc := w.Getattr("/", &st, ^uint64(0)); rc != 0 {
			t.Fatalf("getattr /: %d", rc)
		}
		if st.Mode != S_IFDIR|0o555 || st.Uid != 501 || st.Gid != 20 {
			t.Errorf("root: mode %o uid %d gid %d; want a 0555 folder owned as the file system's root", st.Mode, st.Uid, st.Gid)
		}
		if st.Ino == rootIno {
			t.Errorf("root has the inode number of the top folder (%d)", st.Ino)
		}
		var names []string
		var topMode uint32
		rc := w.Readdir("/", func(name string, s *Stat_t, ofst int64) bool {
			names = append(names, name)
			if name == "Teleport" && s != nil {
				topMode = s.Mode
			}
			return true
		}, 0, ^uint64(0))
		if rc != 0 || !reflect.DeepEqual(names, []string{".", "..", "Teleport"}) {
			t.Errorf("readdir /: %d %v; want 0 [. .. Teleport]", rc, names)
		}
		if topMode != S_IFDIR|0o755 {
			t.Errorf("readdir / gave the top folder mode %o; want the file system root's %o", topMode, S_IFDIR|0o755)
		}
	}
}

func TestTopFolder_PassesPathsUnderTheTopFolder(t *testing.T) {
	r := &recFSEx{}
	w := newTopFolderFS(r, "Teleport", false)
	ex, ok := w.(FileSystemOpenEx)
	if !ok {
		t.Fatal("the wrapper of a file system with OpenEx does not implement FileSystemOpenEx")
	}
	if _, ok := newTopFolderFS(&recFS{}, "Teleport", false).(FileSystemOpenEx); ok {
		t.Error("the wrapper of a file system without OpenEx implements FileSystemOpenEx")
	}
	fh := ^uint64(0)
	w.Getattr("/Teleport", &Stat_t{}, fh)
	w.Getattr("/Teleport/a", &Stat_t{}, fh)
	w.Mkdir("/Teleport/d", 0o755)
	w.Rename("/Teleport/a", "/Teleport/d/a")
	w.Symlink("/abs/target", "/Teleport/l")
	ex.CreateEx("/Teleport/n", 0o644, &FileInfo_t{})
	ex.OpenEx("/Teleport/n", &FileInfo_t{})
	w.Opendir("/Teleport")
	w.Readdir("/Teleport", func(string, *Stat_t, int64) bool { return true }, 0, fh)
	w.Statfs("/", &Statfs_t{})
	w.Statfs("/Teleport/d", &Statfs_t{})
	w.Chmod("/Teleport", 0o700)
	want := []string{"Getattr /", "Getattr /a", "Mkdir /d", "Rename /a /d/a", "Symlink /abs/target /l",
		"CreateEx /n", "OpenEx /n", "Opendir /", "Readdir /", "Statfs /", "Statfs /d", "Chmod /"}
	if !reflect.DeepEqual(r.calls, want) {
		t.Errorf("calls the file system got:\n%v\nwant\n%v", r.calls, want)
	}
}

func TestTopFolder_NotifyPathsAndOption(t *testing.T) {
	host := NewFileSystemHost(&recFSEx{})
	for _, p := range []string{"/", "/a", ""} {
		if got := host.outerPath(p); got != p {
			t.Errorf("without a top folder outerPath(%q) = %q", p, got)
		}
	}
	host.setTopFolder("Teleport")
	host.setTopFolder("Teleport") // a second mount wraps once
	if _, twice := unwrapTopFolder(host.fsop).(topFolderFSEx); twice {
		t.Error("the file system is wrapped twice")
	}
	for p, want := range map[string]string{"/": "/Teleport", "/a": "/Teleport/a", "/a/b": "/Teleport/a/b", "": ""} {
		if got := host.outerPath(p); got != want {
			t.Errorf("outerPath(%q) = %q; want %q", p, got, want)
		}
	}
	host.setTopFolder("")
	if _, ok := host.fsop.(*recFSEx); !ok || host.outerPath("/a") != "/a" {
		t.Errorf("setTopFolder(\"\") left %T and outerPath(/a) = %q", host.fsop, host.outerPath("/a"))
	}
	for _, c := range []struct {
		opts []string
		top  string
		rest []string
	}{
		{[]string{"-o", "backend=fskit,topfolder=Teleport"}, "Teleport", nil},
		{[]string{"-o", "ro,topfolder=Teleport"}, "Teleport", []string{"-o", "ro"}},
		{[]string{"-otopfolder=T", "-d"}, "T", []string{"-d"}},
		{[]string{"-o", "ro"}, "", []string{"-o", "ro"}},
	} {
		m := parseMountOptions(c.opts)
		if m.topFolder != c.top || !reflect.DeepEqual(m.rest, c.rest) {
			t.Errorf("parseMountOptions(%q): top %q rest %q; want %q %q", c.opts, m.topFolder, m.rest, c.top, c.rest)
		}
	}
}
