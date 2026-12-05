package wire

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"testing"
)

// attrCorpus is real metadata to test on: the entries under $KFS_CORPUS
// (default GOROOT/src) in pages of at most 200, as enumerateDirectory sends
// them, up to $KFS_CORPUS_N records (default 1024, about 100 KB).
func attrCorpus(tb testing.TB) [][]Attr {
	root := os.Getenv("KFS_CORPUS")
	if root == "" {
		root = filepath.Join(runtime.GOROOT(), "src")
	}
	limit := 1024
	if n, err := strconv.Atoi(os.Getenv("KFS_CORPUS_N")); err == nil && n > 0 {
		limit = n
	}
	var st syscall.Stat_t
	if err := syscall.Lstat(root, &st); err != nil {
		tb.Skip("no corpus:", err)
	}
	var pages [][]Attr
	total := 0
	stack := []string{root}
	inos := []uint64{st.Ino}
	for len(stack) > 0 && total < limit {
		dir, parent := stack[len(stack)-1], inos[len(inos)-1]
		stack, inos = stack[:len(stack)-1], inos[:len(inos)-1]
		f, err := os.Open(dir)
		if err != nil {
			continue
		}
		names, _ := f.Readdirnames(-1)
		f.Close()
		sortStrings(names)
		var page []Attr
		for _, name := range names {
			p := filepath.Join(dir, name)
			if syscall.Lstat(p, &st) != nil {
				continue
			}
			page = append(page, attrOf(&st, parent))
			if st.Mode&syscall.S_IFMT == syscall.S_IFDIR {
				stack, inos = append(stack, p), append(inos, st.Ino)
			}
			if len(page) == 200 || total+len(page) == limit {
				pages, total, page = append(pages, page), total+len(page), nil
				if total == limit {
					break
				}
			}
		}
		if len(page) > 0 {
			pages, total = append(pages, page), total+len(page)
		}
	}
	return pages
}

func attrOf(st *syscall.Stat_t, parent uint64) Attr {
	ns := func(t syscall.Timespec) Time { return Time(t.Sec*1e9 + t.Nsec) }
	types := map[uint16]ItemType{
		syscall.S_IFREG: 1, syscall.S_IFDIR: 2, syscall.S_IFLNK: 3, syscall.S_IFIFO: 4,
		syscall.S_IFCHR: 5, syscall.S_IFBLK: 6, syscall.S_IFSOCK: 7,
	}
	return Attr{
		Type: types[st.Mode&syscall.S_IFMT], Mode: uint32(st.Mode & 07777), LinkCount: uint32(st.Nlink),
		UID: st.Uid, GID: st.Gid, Flags: st.Flags, Size: uint64(st.Size), AllocSize: uint64(st.Blocks) * 512,
		FileID: ItemID(st.Ino), ParentID: ItemID(parent),
		AccessTime: ns(st.Atimespec), ModifyTime: ns(st.Mtimespec), ChangeTime: ns(st.Ctimespec),
		BirthTime: ns(st.Birthtimespec),
	}
}
