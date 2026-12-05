//go:build darwin && cgo
// +build darwin,cgo

package fuse

import (
	"hash/fnv"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/KeibiSoft/KeibiDrop/keibifs/internal/fskit"
	"github.com/KeibiSoft/KeibiDrop/keibifs/wire"
)

// FSKit's FSAccessMask bits (FSVolume.h:888) and open modes (FREAD, FWRITE).
const (
	fsAccessRead    = 1 << 1
	fsAccessWrite   = 1 << 2
	fsAccessExecute = 1 << 3
	fsAccessDelete  = 1 << 4
	fsModeRead      = 1
	fsModeWrite     = 2
	maxPageEntries  = 512
)

func errnoOf(rc int) int32 {
	if rc < 0 {
		return int32(-rc)
	}
	return 0
}

func itemType(mode uint32) wire.ItemType {
	switch mode & S_IFMT {
	case S_IFREG:
		return 1
	case S_IFDIR:
		return 2
	case S_IFLNK:
		return 3
	case S_IFIFO:
		return 4
	case S_IFCHR:
		return 5
	case S_IFBLK:
		return 6
	case S_IFSOCK:
		return 7
	}
	return 0
}

func timeOf(t Timespec) wire.Time { return wire.Time(t.Sec*1e9 + t.Nsec) }

func timespecOf(t wire.Time) Timespec {
	s, ns := int64(t)/1e9, int64(t)%1e9
	if ns < 0 {
		s, ns = s-1, ns+1e9
	}
	return Timespec{Sec: s, Nsec: ns}
}

// statMask is what a cgofuse Stat_t fills of FSKit's attributes.
const statMask = wire.AttrType | wire.AttrMode | wire.AttrLinkCount | wire.AttrUID | wire.AttrGID | wire.AttrFlags |
	wire.AttrSize | wire.AttrAllocSize | wire.AttrFileID | wire.AttrParentID | wire.AttrAccessTime |
	wire.AttrModifyTime | wire.AttrChangeTime | wire.AttrBirthTime

// fileID is what FSKit reports as an item's file ID: the file system's own
// inode number with SetUseIno, else the item ID; the root is always 2.
func (b *bridge) fileID(id uint64, st *Stat_t) uint64 {
	if id == rootID {
		return rootID
	}
	if b.host.useIno && st.Ino > rootID {
		return st.Ino
	}
	return id
}

// entryID names a directory entry FSKit holds no item for: the inode number
// when there is one, else a hash of its path above the item IDs' range.
func (b *bridge) entryID(path string, e *dirEntry) uint64 {
	if e.hasStat && b.host.useIno && e.stat.Ino > rootID {
		return e.stat.Ino
	}
	h := fnv.New64a()
	h.Write([]byte(path))
	return h.Sum64() | 1<<62
}

func (b *bridge) attrOf(a *wire.Attr, st *Stat_t, id, parent uint64) wire.AttrMask {
	a.Type = itemType(st.Mode)
	a.Mode = st.Mode & 07777
	a.LinkCount = st.Nlink
	a.UID, a.GID = st.Uid, st.Gid
	if b.uid >= 0 { // -o uid=N: macFUSE's option, the owner of every item
		a.UID = uint32(b.uid)
	}
	if b.gid >= 0 {
		a.GID = uint32(b.gid)
	}
	a.Flags = st.Flags
	a.Size = uint64(st.Size)
	if st.Mode&S_IFMT == S_IFREG && b.nodes != nil {
		b.nodes.with(id, func(n *node) { n.size = st.Size })
	}
	a.AllocSize = uint64(st.Blocks) * 512
	a.FileID = wire.ItemID(b.fileID(id, st))
	a.ParentID = wire.ItemID(parent)
	if id == rootID {
		a.ParentID = 1
	}
	a.AccessTime, a.ModifyTime, a.ChangeTime = timeOf(st.Atim), timeOf(st.Mtim), timeOf(st.Ctim)
	a.BirthTime = timeOf(st.Birthtim)
	return statMask
}

// fskitOpLabels names FSKit ops for the watchdog, built once so a call costs no
// allocation.
var fskitOpLabels = func() (t [64]string) {
	for i := range t {
		t[i] = "fskit-op-" + strconv.Itoa(i)
	}
	return t
}()

func fskitOpLabel(op wire.Op) string {
	if int(op) < len(fskitOpLabels) {
		return fskitOpLabels[op]
	}
	return "fskit-op"
}

// handle answers one request and publishes the reply. A panic carrying a
// fuse.Error becomes that errno, any other panic EIO, as in cgofuse.
func (b *bridge) handle(s *fskit.Slot) {
	op := s.Op()
	if op != wire.OpWaitInvalidate && b.host != nil { // a long poll waits by design
		defer b.host.watch.begin(fskitOpLabel(op))()
	}
	used := (s.ReqVar() + 7) &^ 7
	errno := int32(0)
	var t0 time.Time
	if b.counting {
		t0 = time.Now()
	}
	defer func() {
		if r := recover(); r != nil {
			if e, ok := r.(Error); ok {
				errno = int32(-e)
			} else {
				errno = int32(EIO)
			}
		}
		if b.counting && op != wire.OpWaitInvalidate { // a long poll is not a call
			b.count(op, t0)
			if op == wire.OpLookup && errno == int32(ENOENT) {
				atomic.AddInt64(&b.stats.lookupMiss, 1)
			}
		}
		s.Reply(errno)
		if op == wire.OpDeactivate {
			b.region.Stop()
		}
	}()
	switch op {
	case wire.OpActivate:
		errno = b.activate(s, &used)
	case wire.OpDeactivate:
		// End the module's long poll first, so its thread is gone before the
		// volume is (the reply to this request follows in the defer).
		b.inval.close()
	case wire.OpWaitInvalidate:
		errno = b.waitInvalidate(s, &used)
	case wire.OpStatistics:
		errno = b.statistics(s, &used)
	case wire.OpGetAttr:
		errno = b.getAttr(s, &used)
	case wire.OpSetAttr:
		errno = b.setAttr(s, &used)
	case wire.OpLookup:
		errno = b.lookup(s, &used)
	case wire.OpReclaim:
		var in wire.ReclaimIn
		in.Decode(s.Req, s.Var)
		if path, fh, isDir := b.nodes.reclaim(uint64(in.Item)); fh != ^uint64(0) {
			b.release(path, fh, isDir)
		}
	case wire.OpReadLink:
		errno = b.readLink(s, &used)
	case wire.OpCreate:
		errno = b.create(s, &used)
	case wire.OpSymlink:
		errno = b.symlink(s, &used)
	case wire.OpLink:
		errno = b.link(s)
	case wire.OpRemove:
		errno = b.remove(s)
	case wire.OpRename:
		errno = b.rename(s)
	case wire.OpEnumerate:
		errno = b.enumerate(s, &used)
	case wire.OpOpen:
		errno = b.open(s)
		if errno == 0 {
			out := wire.OpenOut{Grant: b.grant}
			out.Encode(s.Resp, s.Var, &used)
		}
	case wire.OpClose:
		errno = b.close(s)
	case wire.OpRead:
		errno = b.read(s, &used)
	case wire.OpWrite:
		errno = b.write(s, &used)
	case wire.OpGetXattr:
		errno = b.getXattr(s, &used)
	case wire.OpSetXattr:
		errno = b.setXattr(s)
	case wire.OpListXattrs:
		errno = b.listXattrs(s, &used)
	case wire.OpAccess:
		errno = b.access(s, &used)
	default:
		errno = int32(ENOSYS)
	}
}

func (b *bridge) activate(s *fskit.Slot, used *int) int32 {
	var st Stat_t
	if rc := b.fs.Getattr("/", &st, ^uint64(0)); rc != 0 {
		return errnoOf(rc)
	}
	out := wire.ActivateOut{Root: rootID}
	out.AttrMask = b.attrOf(&out.Attr, &st, rootID, 1)
	out.Encode(s.Resp, s.Var, used)
	return 0
}

func (b *bridge) statistics(s *fskit.Slot, used *int) int32 {
	var st Statfs_t
	if rc := b.fs.Statfs("/", &st); rc != 0 && rc != -ENOSYS {
		return errnoOf(rc)
	}
	// Block counts are in Bsize units, as macFUSE reads them; cgofuse's own
	// passthrough example sets Frsize to 1 next to counts in 4 KiB units.
	bs := st.Bsize
	if bs == 0 {
		bs = st.Frsize
	}
	out := wire.StatisticsOut{StatMask: wire.StatfsAll}
	out.Stat = wire.Statfs{BlockSize: bs, TotalBlocks: st.Blocks, AvailableBlocks: st.Bavail, FreeBlocks: st.Bfree,
		TotalFiles: st.Files, FreeFiles: st.Ffree, NameMax: st.Namemax}
	out.Encode(s.Resp, s.Var, used)
	return 0
}

func (b *bridge) getAttr(s *fskit.Slot, used *int) int32 {
	var in wire.GetAttrIn
	in.Decode(s.Req, s.Var)
	id := uint64(in.Item)
	path, fh, _, ok := b.nodes.info(id)
	if !ok {
		return int32(ENOENT)
	}
	var st Stat_t
	if rc := b.fs.Getattr(path, &st, fh); rc != 0 {
		return errnoOf(rc)
	}
	var out wire.GetAttrOut
	out.AttrMask = b.attrOf(&out.Attr, &st, id, b.parentOf(id))
	out.Encode(s.Resp, s.Var, used)
	return 0
}

func (b *bridge) parentOf(id uint64) uint64 {
	p := uint64(1)
	b.nodes.with(id, func(n *node) {
		if id != rootID {
			p = n.parent
		}
	})
	return p
}

// setAttr applies one cgofuse call per attribute in the request, in
// FSItemAttribute bit order, stopping at the first error.
func (b *bridge) setAttr(s *fskit.Slot, used *int) int32 {
	var in wire.SetAttrIn
	in.Decode(s.Req, s.Var)
	id := uint64(in.Item)
	path, fh, _, ok := b.nodes.info(id)
	if !ok {
		return int32(ENOENT)
	}
	m, a := in.SetMask, &in.Set
	rc := 0
	if m&wire.AttrMode != 0 {
		if f, ok := b.fs.(FileSystemChmod3); ok {
			rc = f.Chmod3(path, a.Mode, fh)
		} else {
			rc = b.fs.Chmod(path, a.Mode)
		}
	}
	if rc == 0 && m&(wire.AttrUID|wire.AttrGID) != 0 {
		uid, gid := ^uint32(0), ^uint32(0)
		if m&wire.AttrUID != 0 {
			uid = a.UID
		}
		if m&wire.AttrGID != 0 {
			gid = a.GID
		}
		if f, ok := b.fs.(FileSystemChown3); ok {
			rc = f.Chown3(path, uid, gid, fh)
		} else {
			rc = b.fs.Chown(path, uid, gid)
		}
	}
	if rc == 0 && m&wire.AttrFlags != 0 {
		rc = -ENOTSUP
		if f, ok := b.fs.(FileSystemChflags); ok {
			if rc = f.Chflags(path, a.Flags); rc == -ENOSYS {
				rc = -ENOTSUP
			}
		}
	}
	if rc == 0 && m&wire.AttrSize != 0 {
		rc = b.fs.Truncate(path, int64(a.Size), fh)
	}
	if rc == 0 && m&(wire.AttrAccessTime|wire.AttrModifyTime) != 0 {
		var st Stat_t
		if m&(wire.AttrAccessTime|wire.AttrModifyTime) != wire.AttrAccessTime|wire.AttrModifyTime {
			rc = b.fs.Getattr(path, &st, fh)
		}
		tmsp := []Timespec{st.Atim, st.Mtim}
		if m&wire.AttrAccessTime != 0 {
			tmsp[0] = timespecOf(a.AccessTime)
		}
		if m&wire.AttrModifyTime != 0 {
			tmsp[1] = timespecOf(a.ModifyTime)
		}
		if rc == 0 {
			if f, ok := b.fs.(FileSystemUtimens3); ok {
				rc = f.Utimens3(path, tmsp, fh)
			} else {
				rc = b.fs.Utimens(path, tmsp)
			}
		}
	}
	if rc == 0 && m&wire.AttrBirthTime != 0 {
		if f, ok := b.fs.(FileSystemSetcrtime); ok {
			rc = f.Setcrtime(path, timespecOf(a.BirthTime))
		}
	}
	if rc == 0 && m&wire.AttrChangeTime != 0 {
		if f, ok := b.fs.(FileSystemSetchgtime); ok {
			rc = f.Setchgtime(path, timespecOf(a.ChangeTime))
		}
	}
	if rc != 0 {
		return errnoOf(rc)
	}
	var st Stat_t
	if rc := b.fs.Getattr(path, &st, fh); rc != 0 {
		return errnoOf(rc)
	}
	var out wire.SetAttrOut
	out.AttrMask = b.attrOf(&out.Attr, &st, id, b.parentOf(id))
	out.Encode(s.Resp, s.Var, used)
	return 0
}

func (b *bridge) lookup(s *fskit.Slot, used *int) int32 {
	var in wire.LookupIn
	in.Decode(s.Req, s.Var)
	name := string(in.Name)
	path, ok := b.nodes.child(uint64(in.Dir), name)
	if !ok {
		return int32(ENOENT)
	}
	var st Stat_t
	if rc := b.fs.Getattr(path, &st, ^uint64(0)); rc != 0 {
		return errnoOf(rc)
	}
	id := b.nodes.enter(uint64(in.Dir), name, st.Mode&S_IFMT == S_IFDIR)
	out := wire.LookupOut{Item: wire.ItemID(id), Type: itemType(st.Mode)}
	out.AttrMask = b.attrOf(&out.Attr, &st, id, uint64(in.Dir))
	out.Encode(s.Resp, s.Var, used)
	return 0
}

func (b *bridge) readLink(s *fskit.Slot, used *int) int32 {
	var in wire.ReadLinkIn
	in.Decode(s.Req, s.Var)
	path, _, _, ok := b.nodes.info(uint64(in.Item))
	if !ok {
		return int32(ENOENT)
	}
	rc, target := b.fs.Readlink(path)
	if rc != 0 {
		return errnoOf(rc)
	}
	out := wire.ReadLinkOut{Target: wire.Bytes(target)}
	out.Encode(s.Resp, s.Var, used)
	return 0
}

// create makes a file the way cgofuse's glue did: CreateEx or Create, and on
// ENOSYS Mknod; the handle is released at once because FSKit opens the new
// item with a separate open call.
func (b *bridge) create(s *fskit.Slot, used *int) int32 {
	var in wire.CreateIn
	in.Decode(s.Req, s.Var)
	name := string(in.Name)
	path, ok := b.nodes.child(uint64(in.Dir), name)
	if !ok {
		return int32(ENOENT)
	}
	mode := in.Set.Mode & 07777
	if in.SetMask&wire.AttrMode == 0 {
		mode = 0644
	}
	rc := 0
	switch in.Type {
	case 2:
		if in.SetMask&wire.AttrMode == 0 {
			mode = 0755
		}
		rc = b.fs.Mkdir(path, mode)
	case 1:
		if f, ok := b.fs.(FileSystemOpenEx); ok {
			fi := FileInfo_t{Flags: O_CREAT | O_RDWR}
			rc = f.CreateEx(path, mode, &fi)
			if rc == -ENOSYS {
				rc = b.fs.Mknod(path, S_IFREG|mode, 0)
			} else if rc == 0 {
				b.fs.Release(path, fi.Fh)
			}
		} else {
			var fh uint64
			rc, fh = b.fs.Create(path, O_CREAT|O_RDWR, mode)
			if rc == -ENOSYS {
				rc = b.fs.Mknod(path, S_IFREG|mode, 0)
			} else if rc == 0 {
				b.fs.Release(path, fh)
			}
		}
	case 4:
		rc = b.fs.Mknod(path, S_IFIFO|mode, 0)
	case 7:
		rc = b.fs.Mknod(path, S_IFSOCK|mode, 0)
	default:
		rc = -EINVAL
	}
	if rc != 0 {
		return errnoOf(rc)
	}
	return b.entered(s, used, uint64(in.Dir), name, path)
}

// entered looks up a new item, enters it in the node table and replies with
// its ID and attributes, for create and symlink.
func (b *bridge) entered(s *fskit.Slot, used *int, dir uint64, name, path string) int32 {
	var st Stat_t
	if rc := b.fs.Getattr(path, &st, ^uint64(0)); rc != 0 {
		return errnoOf(rc)
	}
	id := b.nodes.enter(dir, name, st.Mode&S_IFMT == S_IFDIR)
	out := wire.CreateOut{Item: wire.ItemID(id)}
	out.AttrMask = b.attrOf(&out.Attr, &st, id, dir)
	out.Encode(s.Resp, s.Var, used)
	return 0
}

func (b *bridge) symlink(s *fskit.Slot, used *int) int32 {
	var in wire.SymlinkIn
	in.Decode(s.Req, s.Var)
	name := string(in.Name)
	path, ok := b.nodes.child(uint64(in.Dir), name)
	if !ok {
		return int32(ENOENT)
	}
	if rc := b.fs.Symlink(string(in.Target), path); rc != 0 {
		return errnoOf(rc)
	}
	return b.entered(s, used, uint64(in.Dir), name, path)
}

func (b *bridge) link(s *fskit.Slot) int32 {
	var in wire.LinkIn
	in.Decode(s.Req, s.Var)
	old, _, _, ok := b.nodes.info(uint64(in.Item))
	path, ok2 := b.nodes.child(uint64(in.Dir), string(in.Name))
	if !ok || !ok2 || old == "" {
		return int32(ENOENT)
	}
	return errnoOf(b.fs.Link(old, path))
}

func (b *bridge) remove(s *fskit.Slot) int32 {
	var in wire.RemoveIn
	in.Decode(s.Req, s.Var)
	name := string(in.Name)
	path, ok := b.nodes.child(uint64(in.Dir), name)
	if !ok {
		return int32(ENOENT)
	}
	_, _, isDir, _ := b.nodes.info(uint64(in.Item))
	var rc int
	if isDir {
		rc = b.fs.Rmdir(path)
	} else {
		rc = b.fs.Unlink(path)
	}
	if rc != 0 {
		return errnoOf(rc)
	}
	b.nodes.unlink(uint64(in.Dir), name)
	return 0
}

func (b *bridge) rename(s *fskit.Slot) int32 {
	var in wire.RenameIn
	in.Decode(s.Req, s.Var)
	from, to := string(in.From), string(in.To)
	oldpath, ok := b.nodes.child(uint64(in.FromDir), from)
	newpath, ok2 := b.nodes.child(uint64(in.ToDir), to)
	if !ok || !ok2 {
		return int32(ENOENT)
	}
	var rc int
	if f, ok := b.fs.(FileSystemRename3); ok {
		rc = f.Rename3(oldpath, newpath, 0)
	} else {
		rc = b.fs.Rename(oldpath, newpath)
	}
	if rc != 0 {
		return errnoOf(rc)
	}
	b.nodes.move(uint64(in.FromDir), from, uint64(in.ToDir), to)
	return 0
}

// enumerate reads the whole directory on cookie 0 (or a stale verifier),
// keeps the listing until the next cookie 0, and returns a page of it from
// the cookie on: each entry's header, its attributes if asked for, its name.
func (b *bridge) enumerate(s *fskit.Slot, used *int) int32 {
	var in wire.EnumerateIn
	in.Decode(s.Req, s.Var)
	dir := uint64(in.Dir)
	path, _, _, ok := b.nodes.info(dir)
	if !ok || path == "" {
		return int32(ENOENT)
	}
	var list []dirEntry
	var verifier uint64
	b.nodes.with(dir, func(n *node) { list, verifier = n.list, n.verifier })
	if in.Cookie == 0 || list == nil || in.Verifier != verifier {
		fh := ^uint64(0)
		rc := 0
		rc, fh = b.fs.Opendir(path)
		if rc == -ENOSYS {
			rc, fh = 0, ^uint64(0)
		}
		if rc != 0 {
			return errnoOf(rc)
		}
		list = list[:0:0]
		rc = b.fs.Readdir(path, func(name string, st *Stat_t, ofst int64) bool {
			e := dirEntry{name: name}
			if st != nil {
				e.stat, e.hasStat = *st, true
			}
			list = append(list, e)
			return true
		}, 0, fh)
		b.fs.Releasedir(path, fh)
		if rc != 0 {
			return errnoOf(rc)
		}
		b.mu.Lock()
		b.gen++
		verifier = b.gen
		b.mu.Unlock()
		b.nodes.with(dir, func(n *node) { n.list, n.verifier = list, verifier })
	}
	wanted := wire.AttrMask(in.Wanted)
	start := *used
	var entries uint32
	for k := int(in.Cookie); k < len(list) && entries < maxPageEntries; k++ {
		e := &list[k]
		if wanted != 0 && (e.name == "." || e.name == "..") {
			continue
		}
		size := (wire.EntryFixedSize + len(e.name) + 7) &^ 7
		if wanted != 0 {
			size += wire.AttrFixedSize
		}
		if *used+size > len(s.Var)-8 {
			break
		}
		cpath := path + "/" + e.name
		if path == "/" {
			cpath = "/" + e.name
		}
		var id uint64
		switch e.name {
		case ".":
			id = dir
		case "..":
			id = b.parentOf(dir)
		default:
			id = b.entryID(cpath, e)
		}
		if wanted != 0 && !e.hasStat {
			if rc := b.fs.Getattr(cpath, &e.stat, ^uint64(0)); rc == 0 {
				e.hasStat = true
			}
		}
		ent := wire.Entry{Item: wire.ItemID(id), NextCookie: uint64(k + 1), Size: uint32(size),
			NameLen: uint16(len(e.name)), Type: itemType(e.stat.Mode)}
		p := s.Var[*used : *used+size]
		ent.EncodeFixed(p, wire.EntryAll)
		q := p[wire.EntryFixedSize:]
		if wanted != 0 {
			var a wire.Attr
			b.attrOf(&a, &e.stat, id, dir)
			a.FileID = wire.ItemID(id)
			a.EncodeFixed(q, wanted)
			q = q[wire.AttrFixedSize:]
		}
		copy(q, e.name)
		*used += size
		entries++
	}
	if b.counting {
		atomic.AddInt64(&b.stats.packed, int64(entries))
	}
	out := wire.EnumerateOut{NewVerifier: verifier, Entries: entries, Page: wire.Page(s.Var[start:*used])}
	out.Encode(s.Resp, s.Var, used)
	return 0
}

// open keeps one handle per item, opened with every mode asked for so far.
func (b *bridge) open(s *fskit.Slot) int32 {
	var in wire.OpenIn
	in.Decode(s.Req, s.Var)
	id := uint64(in.Item)
	path, fh, isDir, ok := b.nodes.info(id)
	if !ok {
		return int32(ENOENT)
	}
	var have uint32
	b.nodes.with(id, func(n *node) { have = n.modes })
	want := have | uint32(in.Modes)
	if fh != ^uint64(0) && want == have {
		return 0
	}
	var rc int
	var nfh uint64
	if isDir {
		rc, nfh = b.fs.Opendir(path)
		if rc == -ENOSYS {
			rc, nfh = 0, ^uint64(0)
		}
	} else {
		flags := O_RDONLY
		switch {
		case want&(fsModeRead|fsModeWrite) == fsModeRead|fsModeWrite:
			flags = O_RDWR
		case want&fsModeWrite != 0:
			flags = O_WRONLY
		}
		if f, ok := b.fs.(FileSystemOpenEx); ok {
			fi := FileInfo_t{Flags: flags}
			rc = f.OpenEx(path, &fi)
			nfh = fi.Fh
		} else {
			rc, nfh = b.fs.Open(path, flags)
		}
	}
	if rc != 0 {
		return errnoOf(rc)
	}
	b.nodes.with(id, func(n *node) { n.fh, n.modes = nfh, want })
	if fh != ^uint64(0) {
		b.release(path, fh, isDir)
	}
	return 0
}

// close releases the handle once FSKit keeps no mode open.
func (b *bridge) close(s *fskit.Slot) int32 {
	var in wire.CloseIn
	in.Decode(s.Req, s.Var)
	id := uint64(in.Item)
	path, fh, isDir, ok := b.nodes.info(id)
	if !ok || fh == ^uint64(0) || in.Keep != 0 {
		return 0
	}
	b.nodes.with(id, func(n *node) { n.fh, n.modes = ^uint64(0), 0 })
	return errnoOf(b.release(path, fh, isDir))
}

// release closes a handle; a file system without Release (ENOSYS) is fine.
func (b *bridge) release(path string, fh uint64, isDir bool) int {
	var rc int
	if isDir {
		rc = b.fs.Releasedir(path, fh)
	} else {
		b.fs.Flush(path, fh)
		rc = b.fs.Release(path, fh)
	}
	if rc == -ENOSYS {
		return 0
	}
	return rc
}

// read fills the reply's span in place: the bytes go from the file system
// straight into shared memory.
func (b *bridge) read(s *fskit.Slot, used *int) int32 {
	var in wire.ReadIn
	in.Decode(s.Req, s.Var)
	path, fh, _, ok := b.nodes.info(uint64(in.Item))
	if !ok {
		return int32(ENOENT)
	}
	n := int(in.Length)
	if room := len(s.Var) - *used; n > room {
		n = room
	}
	buf := wire.Reserve(s.Var, used, n)
	got := b.fs.Read(path, buf, in.Offset, fh)
	if got < 0 {
		return errnoOf(got)
	}
	if b.counting {
		atomic.AddInt64(&b.stats.readBytes, int64(got))
	}
	if got < n {
		var known int64
		b.nodes.with(uint64(in.Item), func(nd *node) { known = nd.size })
		if in.Offset+int64(got) < known {
			// The file ends before the size the kernel holds, and FSKit reads
			// up to that size: drop the item's cached attributes and data after
			// this reply.
			go b.host.notifyErrno(path, modeChange)
		}
	}
	out := wire.ReadOut{Data: wire.Bytes(buf[:got])}
	out.Encode(s.Resp, s.Var, used)
	return 0
}

func (b *bridge) write(s *fskit.Slot, used *int) int32 {
	var in wire.WriteIn
	in.Decode(s.Req, s.Var)
	path, fh, _, ok := b.nodes.info(uint64(in.Item))
	if !ok {
		return int32(ENOENT)
	}
	n := b.fs.Write(path, in.Data, in.Offset, fh)
	if n < 0 {
		return errnoOf(n)
	}
	if b.counting {
		atomic.AddInt64(&b.stats.writeBytes, int64(n))
	}
	out := wire.WriteOut{Written: uint64(n)}
	out.Encode(s.Resp, s.Var, used)
	return 0
}

func (b *bridge) getXattr(s *fskit.Slot, used *int) int32 {
	var in wire.GetXattrIn
	in.Decode(s.Req, s.Var)
	if b.counting && in.Item == rootID && string(in.Name) == "kfs.counters" {
		out := wire.GetXattrOut{Value: wire.Bytes(b.countersText())}
		out.Encode(s.Resp, s.Var, used)
		return 0
	}
	path, _, _, ok := b.nodes.info(uint64(in.Item))
	if !ok {
		return int32(ENOENT)
	}
	rc, value := b.fs.Getxattr(path, string(in.Name))
	if rc == -ENOSYS {
		return int32(ENOATTR) // no extended attributes, as macFUSE reports it
	}
	if rc < 0 {
		return errnoOf(rc)
	}
	out := wire.GetXattrOut{Value: wire.Bytes(value)}
	out.Encode(s.Resp, s.Var, used)
	return 0
}

func (b *bridge) setXattr(s *fskit.Slot) int32 {
	var in wire.SetXattrIn
	in.Decode(s.Req, s.Var)
	if b.counting && in.Item == rootID && string(in.Name) == "kfs.reset" {
		b.resetStats()
		return 0
	}
	path, _, _, ok := b.nodes.info(uint64(in.Item))
	if !ok {
		return int32(ENOENT)
	}
	name := string(in.Name)
	var rc int
	switch in.Policy {
	case 3:
		rc = b.fs.Removexattr(path, name)
	case 1:
		rc = b.fs.Setxattr(path, name, in.Value, XATTR_CREATE)
	case 2:
		rc = b.fs.Setxattr(path, name, in.Value, XATTR_REPLACE)
	default:
		rc = b.fs.Setxattr(path, name, in.Value, 0)
	}
	if rc == -ENOSYS {
		return int32(ENOTSUP)
	}
	return errnoOf(rc)
}

func (b *bridge) listXattrs(s *fskit.Slot, used *int) int32 {
	var in wire.ListXattrsIn
	in.Decode(s.Req, s.Var)
	path, _, _, ok := b.nodes.info(uint64(in.Item))
	if !ok {
		return int32(ENOENT)
	}
	var names strings.Builder
	rc := b.fs.Listxattr(path, func(name string) bool {
		names.WriteString(name)
		names.WriteByte(0)
		return true
	})
	if rc < 0 && rc != -ENOSYS { // a file system without xattrs lists none
		return errnoOf(rc)
	}
	out := wire.ListXattrsOut{Names: wire.Bytes(names.String())}
	out.Encode(s.Resp, s.Var, used)
	return 0
}

// access asks the file system; a file system without Access (ENOSYS) allows
// everything, as the kernel then decides on its own under FUSE.
func (b *bridge) access(s *fskit.Slot, used *int) int32 {
	var in wire.AccessIn
	in.Decode(s.Req, s.Var)
	path, _, _, ok := b.nodes.info(uint64(in.Item))
	if !ok {
		return int32(ENOENT)
	}
	var mask uint32
	if in.Mask&fsAccessRead != 0 {
		mask |= 4
	}
	if in.Mask&fsAccessWrite != 0 {
		mask |= 2
	}
	if in.Mask&fsAccessExecute != 0 {
		mask |= 1
	}
	if in.Mask&fsAccessDelete != 0 && b.host.capDeleteAccess {
		mask |= DELETE_OK
	}
	rc := b.fs.Access(path, mask)
	out := wire.AccessOut{Allowed: rc == 0 || rc == -ENOSYS}
	if rc != 0 && rc != -ENOSYS && rc != -EACCES && rc != -EPERM {
		return errnoOf(rc)
	}
	out.Encode(s.Resp, s.Var, used)
	return 0
}
