// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

package common

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	synctracker "github.com/KeibiSoft/KeibiDrop/pkg/sync-tracker"
)

// TestDiffShareStamps pins the no-FUSE edit check: a first sighting is only
// recorded, an unchanged file is quiet, a change is reported once, and only a
// full pass drops names that are not shared.
func TestDiffShareStamps(t *testing.T) {
	stamps := map[string]shareStamp{
		"/d/a": {size: 10, mtime: 100},
		"/d/b": {size: 20, mtime: 200},
	}
	stat := func(p string) (shareStamp, bool) {
		s, ok := stamps[p]
		return s, ok
	}
	items := []shareItem{{name: "a", path: "/d/a"}, {name: "b", path: "/d/b"}}
	seen := map[string]shareStamp{}

	if got := diffShareStamps(seen, items, true, stat); len(got) != 0 {
		t.Fatalf("first sighting reported %v, want nothing", got)
	}
	if got := diffShareStamps(seen, items, true, stat); len(got) != 0 {
		t.Fatalf("unchanged files reported %v, want nothing", got)
	}

	stamps["/d/a"] = shareStamp{size: 10, mtime: 101} // same size, new mtime
	stamps["/d/b"] = shareStamp{size: 21, mtime: 200} // new size, same mtime
	got := diffShareStamps(seen, items, true, stat)
	if len(got) != 2 || got[0].name != "a" || got[1].name != "b" {
		t.Fatalf("changed files reported %v, want a and b", got)
	}
	if got := diffShareStamps(seen, items, true, stat); len(got) != 0 {
		t.Fatalf("a change was reported twice: %v", got)
	}

	// A one-file pass keeps the other names.
	if got := diffShareStamps(seen, items[:1], false, stat); len(got) != 0 {
		t.Fatalf("one-file pass reported %v, want nothing", got)
	}
	if _, ok := seen["b"]; !ok {
		t.Fatal("a one-file pass dropped b")
	}

	// A full pass without b drops it, so a re-share starts from a new baseline.
	diffShareStamps(seen, items[:1], true, stat)
	if _, ok := seen["b"]; ok {
		t.Fatal("a full pass kept b after it was unshared")
	}

	// A file that cannot be stat'ed is skipped and not recorded.
	delete(stamps, "/d/a")
	delete(seen, "a")
	if got := diffShareStamps(seen, items[:1], true, stat); len(got) != 0 {
		t.Fatalf("missing file reported %v, want nothing", got)
	}
	if _, ok := seen["a"]; ok {
		t.Fatal("a missing file was recorded")
	}
}

// TestReannounceCarriesPreviousBase pins that the watcher's re-announce carries
// the previous announce as its base, so a friend with unsynced edits keeps a
// conflict copy. A failed send rolls the entry back.
func TestReannounceCarriesPreviousBase(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "a.bin")
	if err := os.WriteFile(p, make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if first := addFileNotify("a.bin", fi, uint64(fi.ModTime().UnixNano())); first.BaseMtimeNs != 0 {
		t.Fatalf("first announce base = %d, want 0", first.BaseMtimeNs)
	}

	announced := uint64(fi.ModTime().UnixNano())
	st := synctracker.NewSyncTracker()
	st.LocalFiles["a.bin"] = &synctracker.File{Name: "a.bin", RelativePath: "a.bin", RealPathOfFile: p, Size: 4096, LastEditTime: announced}
	seen := map[string]shareStamp{"a.bin": {size: 4096, mtime: int64(announced)}}

	// Append 100 bytes and move the mtime: one change behind the announce.
	f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(make([]byte, 100)); err != nil {
		t.Fatal(err)
	}
	f.Close()
	later := time.Unix(0, int64(announced)).Add(2 * time.Second)
	if err := os.Chtimes(p, later, later); err != nil {
		t.Fatal(err)
	}

	todo := collectReannounces(st, seen, "", statShareStamp)
	if len(todo) != 1 {
		t.Fatalf("got %d re-announces, want 1", len(todo))
	}
	r := todo[0]
	if r.req.BaseMtimeNs != int64(announced) {
		t.Fatalf("base = %d, want the previous watermark %d", r.req.BaseMtimeNs, announced)
	}
	if r.req.Attr.ModificationTime != uint64(later.UnixNano()) || r.req.Attr.Size != 4196 {
		t.Fatalf("notify attr = mtime %d size %d, want %d and 4196", r.req.Attr.ModificationTime, r.req.Attr.Size, later.UnixNano())
	}
	if got := st.LocalFiles["a.bin"]; got.LastEditTime != uint64(later.UnixNano()) || got.Size != 4196 {
		t.Fatalf("entry = %+v, want it moved to the new stamp", got)
	}

	// The send fails: the entry goes back, and the next pass sends the same
	// base again.
	rollbackReannounce(st, &r)
	seen["a.bin"] = retryStamp
	if got := st.LocalFiles["a.bin"]; got.LastEditTime != announced || got.Size != 4096 {
		t.Fatalf("after rollback entry = %+v, want the previous stamp", got)
	}
	retry := collectReannounces(st, seen, "", statShareStamp)
	if len(retry) != 1 || retry[0].req.BaseMtimeNs != int64(announced) {
		t.Fatalf("retry = %+v, want one re-announce with base %d", retry, announced)
	}
}

// BenchmarkShareWatchPass measures one full pass of the edit check over a
// 12,789-file share (the folder of the c42e5d4 drop), stat included. One pass
// runs every shareWatchInterval, so ns/op divided by 2 s is the CPU share.
func BenchmarkShareWatchPass(b *testing.B) {
	dir := b.TempDir()
	const n = 12789
	items := make([]shareItem, n)
	for i := range items {
		p := filepath.Join(dir, "f"+strconv.Itoa(i))
		if err := os.WriteFile(p, []byte{byte(i)}, 0o644); err != nil {
			b.Fatal(err)
		}
		items[i] = shareItem{name: "f" + strconv.Itoa(i), path: p}
	}
	seen := make(map[string]shareStamp, n)
	diffShareStamps(seen, items, true, statShareStamp)
	b.ResetTimer()
	for b.Loop() {
		diffShareStamps(seen, items, true, statShareStamp)
	}
}

// TestStatShareStamp checks the real stat: an append moves the size, a
// same-size rewrite with a new mtime moves the mtime, and a directory is
// skipped.
func TestStatShareStamp(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "f.bin")
	if err := os.WriteFile(p, make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	s1, ok := statShareStamp(p)
	if !ok || s1.size != 4096 {
		t.Fatalf("stat = %+v %v, want size 4096", s1, ok)
	}
	later := time.Unix(0, s1.mtime).Add(2 * time.Second)
	if err := os.Chtimes(p, later, later); err != nil {
		t.Fatal(err)
	}
	s2, _ := statShareStamp(p)
	if s2.size != s1.size || s2.mtime == s1.mtime {
		t.Fatalf("after touch: %+v, want same size and a new mtime than %+v", s2, s1)
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(make([]byte, 100)); err != nil {
		t.Fatal(err)
	}
	f.Close()
	s3, _ := statShareStamp(p)
	if s3.size != 4196 {
		t.Fatalf("after append: size %d, want 4196", s3.size)
	}
	if _, ok := statShareStamp(dir); ok {
		t.Fatal("a directory gave a stamp")
	}
}
