/*
 * topfolder.go
 *
 * Copyright 2026 KeibiSoft S.R.L.
 * SPDX-License-Identifier: AGPL-3.0-only
 */

package fuse

import "strings"

// With "-o topfolder=NAME" the volume root holds only the folder NAME, the file
// system's "/". The root is fixed and refuses every change, as FSKit cannot
// drop a volume root's cached names. outerPath maps notified paths.

// topFolderFS is the file system under its top folder.
type topFolderFS struct {
	fs   FileSystemInterface
	name string // the top folder's name
	top  string // "/" + name
	fold bool   // match the name in any case, on a case-insensitive volume
}

// topFolderFSEx is topFolderFS for a file system with FileSystemOpenEx, which
// it passes on. It implements no other optional interface.
type topFolderFSEx struct{ *topFolderFS }

func newTopFolderFS(fs FileSystemInterface, name string, fold bool) FileSystemInterface {
	t := &topFolderFS{fs: fs, name: name, top: "/" + name, fold: fold}
	if _, ok := fs.(FileSystemOpenEx); ok {
		return topFolderFSEx{t}
	}
	return t
}

// unwrapTopFolder returns the file system a top folder wraps, or fs itself.
func unwrapTopFolder(fs FileSystemInterface) FileSystemInterface {
	switch t := fs.(type) {
	case *topFolderFS:
		return t.fs
	case topFolderFSEx:
		return t.fs
	}
	return fs
}

// inner maps a volume path to the file system's: "/NAME" is "/", "/NAME/a/b"
// is "/a/b". ok is false for the root and for any other name in it.
func (t *topFolderFS) inner(path string) (string, bool) {
	if len(path) < len(t.top) {
		return "", false
	}
	head, rest := path[:len(t.top)], path[len(t.top):]
	if head != t.top && !(t.fold && strings.EqualFold(head, t.top)) {
		return "", false
	}
	switch {
	case rest == "":
		return "/", true
	case rest[0] == '/':
		return rest, true
	}
	return "", false
}

// atRoot tells whether path is the root or a name in it.
func atRoot(path string) bool { return strings.LastIndexByte(path, '/') <= 0 }

// change maps the path of a call that makes, removes or renames a name: EPERM
// in the root, ENOENT under a name the root does not hold.
func (t *topFolderFS) change(path string) (string, int) {
	if atRoot(path) {
		return "", -EPERM
	}
	if p, ok := t.inner(path); ok {
		return p, 0
	}
	return "", -ENOENT
}

// set maps the path of a call that changes an item: EPERM for the root.
func (t *topFolderFS) set(path string) (string, int) {
	if path == "/" {
		return "", -EPERM
	}
	if p, ok := t.inner(path); ok {
		return p, 0
	}
	return "", -ENOENT
}

// rootStat is the root: a read-only folder with the owner and times of the
// file system's "/", and an inode number of its own.
func (t *topFolderFS) rootStat(st *Stat_t) int {
	var in Stat_t
	if rc := t.fs.Getattr("/", &in, ^uint64(0)); rc != 0 {
		return rc
	}
	*st = in
	st.Mode = S_IFDIR | 0o555
	st.Nlink = 3
	st.Ino = 2
	if in.Ino == 2 {
		st.Ino = 1
	}
	return 0
}

func (t *topFolderFS) Init()    { t.fs.Init() }
func (t *topFolderFS) Destroy() { t.fs.Destroy() }

func (t *topFolderFS) Statfs(path string, stat *Statfs_t) int {
	p, ok := t.inner(path)
	if !ok {
		p = "/"
	}
	return t.fs.Statfs(p, stat)
}

func (t *topFolderFS) Mknod(path string, mode uint32, dev uint64) int {
	p, rc := t.change(path)
	if rc != 0 {
		return rc
	}
	return t.fs.Mknod(p, mode, dev)
}

func (t *topFolderFS) Mkdir(path string, mode uint32) int {
	p, rc := t.change(path)
	if rc != 0 {
		return rc
	}
	return t.fs.Mkdir(p, mode)
}

func (t *topFolderFS) Unlink(path string) int {
	p, rc := t.change(path)
	if rc != 0 {
		return rc
	}
	return t.fs.Unlink(p)
}

func (t *topFolderFS) Rmdir(path string) int {
	p, rc := t.change(path)
	if rc != 0 {
		return rc
	}
	return t.fs.Rmdir(p)
}

func (t *topFolderFS) Link(oldpath string, newpath string) int {
	o, rc := t.change(oldpath)
	if rc != 0 {
		return rc
	}
	n, rc := t.change(newpath)
	if rc != 0 {
		return rc
	}
	return t.fs.Link(o, n)
}

// Symlink keeps target as it is: a link's text is not a path in this volume.
func (t *topFolderFS) Symlink(target string, newpath string) int {
	n, rc := t.change(newpath)
	if rc != 0 {
		return rc
	}
	return t.fs.Symlink(target, n)
}

func (t *topFolderFS) Readlink(path string) (int, string) {
	if path == "/" {
		return -EINVAL, ""
	}
	p, ok := t.inner(path)
	if !ok {
		return -ENOENT, ""
	}
	return t.fs.Readlink(p)
}

func (t *topFolderFS) Rename(oldpath string, newpath string) int {
	o, rc := t.change(oldpath)
	if rc != 0 {
		return rc
	}
	n, rc := t.change(newpath)
	if rc != 0 {
		return rc
	}
	return t.fs.Rename(o, n)
}

func (t *topFolderFS) Chmod(path string, mode uint32) int {
	p, rc := t.set(path)
	if rc != 0 {
		return rc
	}
	return t.fs.Chmod(p, mode)
}

func (t *topFolderFS) Chown(path string, uid uint32, gid uint32) int {
	p, rc := t.set(path)
	if rc != 0 {
		return rc
	}
	return t.fs.Chown(p, uid, gid)
}

func (t *topFolderFS) Utimens(path string, tmsp []Timespec) int {
	p, rc := t.set(path)
	if rc != 0 {
		return rc
	}
	return t.fs.Utimens(p, tmsp)
}

func (t *topFolderFS) Access(path string, mask uint32) int {
	if path == "/" {
		if mask&W_OK != 0 {
			return -EACCES
		}
		return 0
	}
	p, ok := t.inner(path)
	if !ok {
		return -ENOENT
	}
	return t.fs.Access(p, mask)
}

func (t *topFolderFS) Create(path string, flags int, mode uint32) (int, uint64) {
	p, rc := t.change(path)
	if rc != 0 {
		return rc, ^uint64(0)
	}
	return t.fs.Create(p, flags, mode)
}

func (t *topFolderFS) Open(path string, flags int) (int, uint64) {
	if path == "/" {
		return 0, ^uint64(0)
	}
	p, ok := t.inner(path)
	if !ok {
		return -ENOENT, ^uint64(0)
	}
	return t.fs.Open(p, flags)
}

func (t *topFolderFS) Getattr(path string, stat *Stat_t, fh uint64) int {
	if path == "/" {
		return t.rootStat(stat)
	}
	p, ok := t.inner(path)
	if !ok {
		return -ENOENT
	}
	return t.fs.Getattr(p, stat, fh)
}

func (t *topFolderFS) Truncate(path string, size int64, fh uint64) int {
	p, rc := t.set(path)
	if rc != 0 {
		return rc
	}
	return t.fs.Truncate(p, size, fh)
}

func (t *topFolderFS) Read(path string, buff []byte, ofst int64, fh uint64) int {
	p, ok := t.inner(path)
	if !ok {
		return -EISDIR
	}
	return t.fs.Read(p, buff, ofst, fh)
}

func (t *topFolderFS) Write(path string, buff []byte, ofst int64, fh uint64) int {
	p, ok := t.inner(path)
	if !ok {
		return -EISDIR
	}
	return t.fs.Write(p, buff, ofst, fh)
}

func (t *topFolderFS) Flush(path string, fh uint64) int {
	p, ok := t.inner(path)
	if !ok {
		return 0
	}
	return t.fs.Flush(p, fh)
}

func (t *topFolderFS) Release(path string, fh uint64) int {
	p, ok := t.inner(path)
	if !ok {
		return 0
	}
	return t.fs.Release(p, fh)
}

func (t *topFolderFS) Fsync(path string, datasync bool, fh uint64) int {
	p, ok := t.inner(path)
	if !ok {
		return 0
	}
	return t.fs.Fsync(p, datasync, fh)
}

func (t *topFolderFS) Opendir(path string) (int, uint64) {
	if path == "/" {
		return 0, ^uint64(0)
	}
	p, ok := t.inner(path)
	if !ok {
		return -ENOENT, ^uint64(0)
	}
	return t.fs.Opendir(p)
}

// Readdir lists the root as ".", ".." and the top folder, with the top
// folder's attributes for a host with readdir-plus.
func (t *topFolderFS) Readdir(path string, fill func(name string, stat *Stat_t, ofst int64) bool,
	ofst int64, fh uint64) int {
	if path == "/" {
		var root, top Stat_t
		if rc := t.rootStat(&root); rc != 0 {
			return rc
		}
		if rc := t.fs.Getattr("/", &top, ^uint64(0)); rc != 0 {
			return rc
		}
		_ = fill(".", &root, 0) && fill("..", nil, 0) && fill(t.name, &top, 0)
		return 0
	}
	p, ok := t.inner(path)
	if !ok {
		return -ENOENT
	}
	return t.fs.Readdir(p, fill, ofst, fh)
}

func (t *topFolderFS) Releasedir(path string, fh uint64) int {
	p, ok := t.inner(path)
	if !ok {
		return 0
	}
	return t.fs.Releasedir(p, fh)
}

func (t *topFolderFS) Fsyncdir(path string, datasync bool, fh uint64) int {
	p, ok := t.inner(path)
	if !ok {
		return 0
	}
	return t.fs.Fsyncdir(p, datasync, fh)
}

func (t *topFolderFS) Setxattr(path string, name string, value []byte, flags int) int {
	p, rc := t.set(path)
	if rc != 0 {
		return rc
	}
	return t.fs.Setxattr(p, name, value, flags)
}

func (t *topFolderFS) Getxattr(path string, name string) (int, []byte) {
	if path == "/" {
		return -ENOATTR, nil
	}
	p, ok := t.inner(path)
	if !ok {
		return -ENOENT, nil
	}
	return t.fs.Getxattr(p, name)
}

func (t *topFolderFS) Removexattr(path string, name string) int {
	p, rc := t.set(path)
	if rc != 0 {
		return rc
	}
	return t.fs.Removexattr(p, name)
}

func (t *topFolderFS) Listxattr(path string, fill func(name string) bool) int {
	if path == "/" {
		return 0
	}
	p, ok := t.inner(path)
	if !ok {
		return -ENOENT
	}
	return t.fs.Listxattr(p, fill)
}

func (t topFolderFSEx) CreateEx(path string, mode uint32, fi *FileInfo_t) int {
	p, rc := t.change(path)
	if rc != 0 {
		return rc
	}
	return t.fs.(FileSystemOpenEx).CreateEx(p, mode, fi)
}

func (t topFolderFSEx) OpenEx(path string, fi *FileInfo_t) int {
	if path == "/" {
		fi.Fh = ^uint64(0)
		return 0
	}
	p, ok := t.inner(path)
	if !ok {
		return -ENOENT
	}
	return t.fs.(FileSystemOpenEx).OpenEx(p, fi)
}
