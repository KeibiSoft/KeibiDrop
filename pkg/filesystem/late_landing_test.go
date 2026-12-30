//go:build !android

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: The friend's bytes for a file arrive while a program saves, cuts, renames
// ABOUTME: or deletes it, or after the friend saved a newer version: they stay out.

package filesystem

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
	"github.com/stretchr/testify/require"
	"github.com/zeebo/xxh3"
)

// lateFriend holds back one answer until the test lets it go: the first read or
// push, or the start of a stream or a push. The answer has the bytes of the version
// the friend had when it was asked.
type lateFriend struct {
	size    atomic.Int64
	version atomic.Int64
	asked   chan struct{} // closed when the question that is held back has come
	answer  chan struct{} // the test closes it to let the answer go
	held    atomic.Bool
	opening bool        // hold back the start of the first stream instead
	pushing bool        // ... or of the first push
	deaf    bool        // the answer was on its way already: a cancel does not end the wait
	noPush  atomic.Bool // refuse whole-file pushes, as a link that is down does
}

func newLateFriend(size int64) *lateFriend {
	p := &lateFriend{asked: make(chan struct{}), answer: make(chan struct{})}
	p.size.Store(size)
	p.version.Store(1)
	return p
}

// promptFriend answers at once.
func promptFriend(size int64) *lateFriend {
	p := newLateFriend(size)
	p.held.Store(true)
	return p
}

// text is what version v of the friend's file has from off on; no byte is zero.
func (p *lateFriend) text(v, off, n int64) []byte {
	out := make([]byte, max(0, min(n, p.size.Load()-off)))
	for i := range out {
		out[i] = fillByte(off + int64(i) + v)
	}
	return out
}

func (p *lateFriend) hold(ctx context.Context) {
	if p.held.Swap(true) {
		return
	}
	close(p.asked)
	if p.deaf {
		ctx = context.Background()
	}
	select {
	case <-p.answer:
	case <-ctx.Done():
	}
}

func (p *lateFriend) OpenRemoteFile(ctx context.Context, _ uint64, _ string) (types.RemoteFileStream, error) {
	if p.opening {
		p.hold(ctx)
	}
	return &lateStream{p}, nil
}

func (p *lateFriend) StreamFile(ctx context.Context, _ string, start uint64) (types.StreamFileReceiver, error) {
	if p.noPush.Load() {
		return nil, io.EOF
	}
	if p.pushing {
		p.hold(ctx)
	}
	return &latePush{p: p, ctx: ctx, version: p.version.Load(), next: int64(start)}, nil
}

type lateStream struct{ p *lateFriend }

func (s *lateStream) ReadAt(ctx context.Context, off, n int64) ([]byte, error) {
	v := s.p.version.Load()
	s.p.hold(ctx)
	return s.p.text(v, off, n), nil
}
func (s *lateStream) Close() error { return nil }

type latePush struct {
	p             *lateFriend
	ctx           context.Context
	version, next int64
}

func (r *latePush) Recv() ([]byte, uint64, uint64, error) {
	r.p.hold(r.ctx)
	data, at := r.p.text(r.version, r.next, 1<<20), r.next
	if len(data) == 0 {
		return nil, 0, uint64(r.p.size.Load()), io.EOF
	}
	r.next += int64(len(data))
	return data, uint64(at), uint64(r.p.size.Load()), nil
}

// lateDir is a session in which the friend shares a.txt, and nobody read it yet.
func lateDir(t *testing.T, p *lateFriend) (d *Dir, onDisk string) {
	t.Helper()
	d, onDisk = lateDirOver(t, t.TempDir(), p)
	var st winfuse.Stat_t
	require.Equal(t, 0, d.Getattr("/a.txt", &st, 0))
	return d, onDisk
}

var lateFriendSaved = time.Now().Add(-time.Hour)

func lateDirOver(t *testing.T, save string, p *lateFriend) (d *Dir, onDisk string) {
	t.Helper()
	d, _ = newDirOver(t, save, p)
	require.NoError(t, d.AddRemoteFile(d.logger, "/a.txt", "a.txt", remoteStat(p.size.Load(), lateFriendSaved)))
	return d, filepath.Join(save, "a.txt")
}

// openAs opens the file. A handle that the test does not close is closed after it:
// Windows cannot remove the temp folder under an open file.
func openAs(t *testing.T, d *Dir, flags int) (fh uint64) {
	t.Helper()
	fi := &winfuse.FileInfo_t{Flags: flags}
	require.Equal(t, 0, d.OpenEx("/a.txt", fi))
	t.Cleanup(func() { d.Release("/a.txt", fi.Fh) })
	return fi.Fh
}

func fileOf(d *Dir) *File {
	d.AfmLock.RLock()
	defer d.AfmLock.RUnlock()
	return d.AllFileMap["/a.txt"]
}

// save empties the file and writes text, as most programs do.
func save(t *testing.T, d *Dir, text string) {
	t.Helper()
	fh := openAs(t, d, os.O_WRONLY)
	require.Equal(t, 0, d.Truncate("/a.txt", 0, fh))
	require.Equal(t, len(text), d.Write("/a.txt", []byte(text), 0, fh))
	require.Equal(t, 0, d.Release("/a.txt", fh))
}

// saveOver writes a new file and renames it over the old one, as most editors do.
func saveOver(t *testing.T, d *Dir, text string) {
	t.Helper()
	fi := &winfuse.FileInfo_t{Flags: os.O_WRONLY | os.O_CREATE}
	require.Equal(t, 0, d.CreateEx("/a.tmp", 0o644, fi))
	require.Equal(t, len(text), d.Write("/a.tmp", []byte(text), 0, fi.Fh))
	require.Equal(t, 0, d.Release("/a.tmp", fi.Fh))
	require.Equal(t, 0, d.Rename("/a.tmp", "/a.txt"))
}

// saveAsNew writes a new file with the name, as programs do that delete or rename
// the old one first.
func saveAsNew(t *testing.T, d *Dir, text string) {
	t.Helper()
	fi := &winfuse.FileInfo_t{Flags: os.O_WRONLY | os.O_CREATE}
	require.Equal(t, 0, d.CreateEx("/a.txt", 0o644, fi))
	require.Equal(t, len(text), d.Write("/a.txt", []byte(text), 0, fi.Fh))
	require.Equal(t, 0, d.Release("/a.txt", fi.Fh))
}

// readStart opens the file, reads its start and closes it, as a preview does.
func readStart(t *testing.T, d *Dir) {
	t.Helper()
	fh := openAs(t, d, os.O_RDONLY)
	require.Equal(t, 4096, d.Read("/a.txt", make([]byte, 4096), 0, fh))
	require.Equal(t, 0, d.Release("/a.txt", fh))
}

func fillEnds(t *testing.T, f *File) {
	t.Helper()
	testkit.Eventually(t, 10*time.Second, time.Millisecond, func() bool { return !f.fillActive.Load() }, "the fill to end")
}

func requireOnDisk(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, len(want), len(got), "the length on disk")
	require.True(t, want == string(got), "the bytes on disk")
}

const saved = "the text that a program saved"

// A read waits for the friend while a program saves the file. The answer that
// comes after the save went over it: "v1-seed-contenthe-fast-clock" (2026-12-30).
func TestLateBytes_OfARead(t *testing.T) {
	p := newLateFriend(15)
	d, path := lateDir(t, p)
	reader := openAs(t, d, os.O_RDONLY)
	read := testkit.Go(func() error {
		d.Read("/a.txt", make([]byte, 15), 0, reader)
		return nil
	})
	<-p.asked
	save(t, d, saved)
	close(p.answer)
	require.NoError(t, read())
	fileOf(d).CacheWg.Wait()
	requireOnDisk(t, path, saved)
}

// A read goes over the end of what is here, and the rest is on its way when the
// file changes. The read gets what the file holds then, all of it of one version.
func TestLateBytes_OfAReadAcrossTwoParts(t *testing.T) {
	const at, n = ProbeFetch - 2048, 4096
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, d *Dir, p *lateFriend)
		want   func(p *lateFriend) []byte
	}{
		{"a program saved it", func(t *testing.T, d *Dir, _ *lateFriend) { save(t, d, saved) },
			func(*lateFriend) []byte { return nil }},
		{"the friend saved it", func(t *testing.T, d *Dir, p *lateFriend) {
			p.version.Store(2)
			require.NoError(t, d.EditRemoteFile(d.logger, "/a.txt", "a.txt", remoteStat(p.size.Load(), time.Now())))
		}, func(p *lateFriend) []byte { return p.text(2, at, n) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newLateFriend(3 * ProbeFetch)
			p.held.Store(true)
			d, _ := lateDir(t, p)
			d.ReadAheadWindowBlocks = 1
			fh := openAs(t, d, os.O_RDONLY)
			require.Equal(t, 1, d.Read("/a.txt", make([]byte, 1), 0, fh)) // the first part
			fileOf(d).CacheWg.Wait()
			p.held.Store(false)
			buf := make([]byte, n)
			var got int
			read := testkit.Go(func() error {
				got = d.Read("/a.txt", buf, at, fh)
				return nil
			})
			<-p.asked
			tc.change(t, d, p)
			close(p.answer)
			require.NoError(t, read())
			want := tc.want(p)
			require.Equal(t, len(want), got)
			require.True(t, bytes.Equal(want, buf[:got]))
		})
	}
}

// A write waits for the part of the friend's that it goes into, and another program
// empties the file meanwhile. The write goes into what is there now.
func TestLateBytes_ForAWrite(t *testing.T) {
	p := newLateFriend(4096)
	d, path := lateDir(t, p)
	fh := openAs(t, d, os.O_RDWR)
	var wrote int
	write := testkit.Go(func() error {
		wrote = d.Write("/a.txt", []byte("more"), int64(len(saved)), fh)
		return nil
	})
	<-p.asked
	save(t, d, saved)
	close(p.answer)
	require.NoError(t, write())
	require.Equal(t, 4, wrote)
	requireOnDisk(t, path, saved+"more")
}

// The same for a whole file that comes in the background: it also gave the saved
// file its old length back.
func TestLateBytes_OfAFill(t *testing.T) {
	p := newLateFriend(3 << 20)
	d, path := lateDir(t, p)
	d.PrefetchOnOpen = true
	openAs(t, d, os.O_RDONLY)
	<-p.asked
	save(t, d, saved)
	close(p.answer)
	fillEnds(t, fileOf(d))
	requireOnDisk(t, path, saved)
}

// The friend saved a new version. A part of the old one that was on its way does
// not go over the new one's.
func TestLateBytes_OfAnOldVersion(t *testing.T) {
	p := newLateFriend(15)
	p.deaf = true
	d, path := lateDir(t, p)
	d.PrefetchOnOpen = true
	fh := openAs(t, d, os.O_RDONLY)
	<-p.asked
	p.version.Store(2)
	require.NoError(t, d.EditRemoteFile(d.logger, "/a.txt", "a.txt", remoteStat(15, time.Now())))
	buf := make([]byte, 15)
	require.Equal(t, 15, d.Read("/a.txt", buf, 0, fh))
	fileOf(d).CacheWg.Wait()
	close(p.answer)
	fillEnds(t, fileOf(d))
	requireOnDisk(t, path, string(p.text(2, 0, 15)))
	require.Equal(t, 15, d.Read("/a.txt", buf, 0, fh))
	require.Equal(t, p.text(2, 0, 15), buf)
}

// An open prepares the friend's version while a program saves the file, in place or
// with a new file. It gave the saved file the length of the friend's and sent its
// reader to the friend.
func TestLateBytes_ForASlowOpen(t *testing.T) {
	for _, how := range []func(*testing.T, *Dir, string){save, saveOver} {
		p := newLateFriend(4096)
		p.opening = true
		d, path := lateDir(t, p)
		fi := &winfuse.FileInfo_t{Flags: os.O_RDONLY}
		open := testkit.Go(func() error {
			d.OpenEx("/a.txt", fi)
			return nil
		})
		<-p.asked
		how(t, d, saved)
		close(p.answer)
		require.NoError(t, open())
		requireOnDisk(t, path, saved)
		buf := make([]byte, 64)
		require.Equal(t, len(saved), d.Read("/a.txt", buf, 0, fi.Fh))
		require.Equal(t, saved, string(buf[:len(saved)]))
		require.Equal(t, 0, d.Release("/a.txt", fi.Fh))
	}
}

// A program has the friend's file open when a new file is renamed over it, and reads
// on. It gets the rest of the old file, as on any disk, and the new file stays as it
// was saved: the parts it read went into that one.
func TestLateBytes_ForAnOldHandle(t *testing.T) {
	p := promptFriend(6 << 20)
	d, path := lateDir(t, p)
	d.ReadAheadWindowBlocks = 1
	fh := openAs(t, d, os.O_RDONLY)
	require.Equal(t, 4096, d.Read("/a.txt", make([]byte, 4096), 0, fh))
	old := fileOf(d)
	saveOver(t, d, saved)
	if runtime.GOOS != "windows" { // there the rename closes the old handles
		buf := make([]byte, 4096)
		require.Equal(t, 4096, d.Read("/a.txt", buf, 5<<20, fh))
		require.Equal(t, p.text(1, 5<<20, 4096), buf)
	}
	old.CacheWg.Wait()
	requireOnDisk(t, path, saved)
}

// The friend's new version has another length. The copy takes it, and a file that a
// program saved or replaced in that moment keeps its own.
func TestSizeCopy(t *testing.T) {
	bm := NewChunkBitmap(100)
	for _, tc := range []struct {
		name string
		f    *File
		want int
	}{
		{"the friend's copy", &File{Bitmap: bm}, 100},
		{"saved here", &File{Bitmap: bm, LocalNewer: true}, len(saved)},
		{"emptied and saved here", &File{LocalNewer: true}, len(saved)},
		{"replaced here", &File{Bitmap: bm, localGone: true}, len(saved)},
		{"a newer version yet", &File{Bitmap: NewChunkBitmap(5)}, len(saved)},
	} {
		tc.f.logger, tc.f.RealPathOfFile = nopLogger(), filepath.Join(t.TempDir(), "a")
		require.NoError(t, os.WriteFile(tc.f.RealPathOfFile, []byte(saved), 0o600))
		tc.f.sizeCopy(bm, 100)
		info, err := os.Stat(tc.f.RealPathOfFile)
		require.NoError(t, err)
		require.EqualValues(t, tc.want, info.Size(), tc.name)
	}
}

// The descriptor that fetched bytes go through is not closed under a write: on Windows
// such a close can wait for ever, and with it the whole folder.
func TestCloseCache_WaitsForALanding(t *testing.T) {
	w, err := os.Create(filepath.Join(t.TempDir(), "a"))
	require.NoError(t, err)
	f := &File{}
	f.metaMu.RLock() // as landChunk does
	closed := testkit.Go(func() error { return f.closeCache(w) })
	time.Sleep(20 * time.Millisecond) // time to go wrong
	_, err = w.WriteAt([]byte("x"), 0)
	require.NoError(t, err, "closed under the write")
	f.metaMu.RUnlock()
	require.NoError(t, closed())
}

// A program has a deleted file open. A fill of it that starts late does not bring the
// name back.
func TestFill_OfADeletedFile(t *testing.T) {
	d, path := lateDir(t, promptFriend(4096))
	openAs(t, d, os.O_RDONLY)
	old := fileOf(d)
	require.Equal(t, 0, d.Unlink("/a.txt"))
	d.startPrefetch(d.logger, old, "/a.txt")
	fillEnds(t, old)
	require.NoFileExists(t, path)
}

// Programs read and write one file side by side, and its parts come in between. A
// write waited for them in a way that Go does not allow, and failed now and then.
func TestReadsBesideWrites_OfAnUnreadFile(t *testing.T) {
	const parts = 32
	for range 20 {
		p := promptFriend(parts * ProbeFetch)
		d, _ := lateDir(t, p)
		d.ReadAheadWindowBlocks = 1
		fh := openAs(t, d, os.O_RDWR)
		all := testkit.GoN(6, func(g int) error {
			buf := make([]byte, 4096)
			for i := range parts {
				at, rc := int64((i*6+g)%parts)*ProbeFetch, 0
				if g%2 == 0 {
					rc = d.Read("/a.txt", buf, at, fh)
				} else {
					rc = d.Write("/a.txt", buf[:16], at+8192, fh)
				}
				if rc < 0 {
					return fmt.Errorf("part %d: error %d", i, rc)
				}
			}
			return nil
		})
		require.NoError(t, all())
	}
}

// A fill is about to begin while the file is deleted, and a program makes a new one
// with the name. The new file is not the fill's.
func TestLateBytes_ForADeletedName(t *testing.T) {
	p := newLateFriend(3 << 20)
	p.pushing, p.deaf = true, true
	d, path := lateDir(t, p)
	d.PrefetchOnOpen = true
	fh := openAs(t, d, os.O_RDONLY)
	<-p.asked
	old := fileOf(d)
	require.Equal(t, 0, d.Release("/a.txt", fh))
	require.Equal(t, 0, d.Unlink("/a.txt"))
	saveAsNew(t, d, saved)
	close(p.answer)
	fillEnds(t, old)
	requireOnDisk(t, path, saved)
}

// A program keeps the old file under another name and saves a new one with the
// name, while a fill of the old one runs. Each name keeps its own bytes.
func TestLateBytes_ForARenamedFile(t *testing.T) {
	p := newLateFriend(3 << 20)
	d, path := lateDir(t, p)
	d.PrefetchOnOpen = true
	fh := openAs(t, d, os.O_RDONLY)
	<-p.asked
	old := fileOf(d)
	require.Equal(t, 0, d.Release("/a.txt", fh))
	require.Equal(t, 0, d.Rename("/a.txt", "/a.txt~"))
	saveAsNew(t, d, saved)
	close(p.answer)
	fillEnds(t, old)
	requireOnDisk(t, path, saved)
	requireOnDisk(t, path+"~", string(p.text(1, 0, p.size.Load())))
}

// A rename over the file that fails leaves the file as it was: it still fills.
func TestFailedRename_LeavesTheFileAFriends(t *testing.T) {
	p := promptFriend(3 << 20)
	d, path := lateDir(t, p)
	require.NotEqual(t, 0, d.Rename("/missing", "/a.txt"))
	d.PrefetchOnOpen = true
	openAs(t, d, os.O_RDONLY)
	fillEnds(t, fileOf(d))
	requireOnDisk(t, path, string(p.text(1, 0, p.size.Load())))
}

// The last bytes of a copy land after another file took its name. The time and mode
// of the friend's file are not for that one.
func TestLateBytes_KeepTheTimeOfAnotherFile(t *testing.T) {
	d := newTestDir(t.TempDir())
	d.PreserveMetadata = true
	path := filepath.Join(d.LocalDownloadFolder, "a")
	require.NoError(t, os.WriteFile(path, []byte(saved), 0o600))
	before, err := os.Stat(path)
	require.NoError(t, err)
	bm := NewChunkBitmap(1)
	bm.Set(0)
	f := &File{logger: nopLogger(), Bitmap: bm, OriginMtimeNs: lateFriendSaved.UnixNano(), localGone: true}
	f.beginDiskWriter()
	f.endDiskWriter(d, path)
	after, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, before.ModTime(), after.ModTime())
}

// A write claims the file before its bytes go to the disk. A part of the friend's
// for the same place waits for the claim and then stays out.
func TestLateBytes_WaitForAWriteThatHasTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a")
	w, err := os.Create(path)
	require.NoError(t, err)
	defer w.Close()
	bm := NewChunkBitmap(5)
	f := &File{Bitmap: bm}
	f.metaMu.Lock() // as Write does
	started := make(chan struct{})
	landing := testkit.Go(func() error {
		close(started)
		_, err := f.markCached(w, bm, []byte("their"), 0, 5)
		return err
	})
	<-started
	time.Sleep(20 * time.Millisecond) // time to go wrong
	requireOnDisk(t, path, "")
	bm.Set(0) // the chunk was fetched for this write
	_, err = w.WriteAt([]byte("saved"), 0)
	require.NoError(t, err)
	f.metaMu.Unlock()
	require.NoError(t, landing())
	requireOnDisk(t, path, "saved")
}

// A file saved over one that was never read whole is this side's own. Its record
// of missing chunks made it the friend's old version again after a restart.
func TestSaveOverAnUnreadFile_SurvivesARestart(t *testing.T) {
	const size = 3 << 20
	p := promptFriend(size)
	d, path := lateDir(t, p)
	d.ReadAheadWindowBlocks = 1
	readStart(t, d)
	require.FileExists(t, BitmapPath(path))
	text := string(bytes.Repeat([]byte("s"), size)) // as long as the friend's
	save(t, d, text)

	again, _ := newDirOver(t, filepath.Dir(path), p)
	buf := make([]byte, size)
	require.Equal(t, len(buf), again.Read("/a.txt", buf, 0, openAs(t, again, os.O_RDONLY)))
	require.True(t, text == string(buf))
	fileOf(again).CacheWg.Wait()
	requireOnDisk(t, path, text)
}

// A program saves a file, the friend edits it, and the program then writes into
// the friend's version, which it never read whole. The friend gets no holes.
func TestWriteAfterTheFriendEditedASavedFile(t *testing.T) {
	p := promptFriend(40 << 20)
	d, path := lateDir(t, p)
	offers := offersOf(t, d, path)
	save(t, d, saved)
	require.NoError(t, d.EditRemoteFileWithBase(d.logger, "/a.txt", "a.txt", remoteStat(p.size.Load(), time.Now().Add(time.Hour)), time.Now().Add(time.Minute).UnixNano()))
	offers.clear()
	fh := openAs(t, d, os.O_RDWR)
	require.Equal(t, 4, d.Write("/a.txt", []byte("mine"), 0, fh))
	require.Equal(t, 0, d.Release("/a.txt", fh))
	want := p.text(1, 0, p.size.Load())
	copy(want, "mine")
	offers.requireOnly(t, want)
}

// An edit waits for its missing chunks when the friend's newer version comes: the
// edit is kept as a conflict copy and nothing waits any more. The friend is not
// told of its own version as if it were an edit of this side.
func TestFriendsEdit_EndsTheWaitOfAnOlderOne(t *testing.T) {
	for _, looked := range []bool{false, true} {
		p := promptFriend(6 << 20)
		p.noPush.Store(true)
		d, path := lateDir(t, p)
		d.ReadAheadWindowBlocks = 1
		offers := offersOf(t, d, path)
		fh := openAs(t, d, os.O_RDWR)
		require.Equal(t, 4, d.Write("/a.txt", []byte("mine"), 0, fh))
		require.Equal(t, 0, d.Release("/a.txt", fh))
		fillEnds(t, fileOf(d))

		p.version.Store(2)
		theirs := time.Now().Add(time.Hour)
		require.NoError(t, d.EditRemoteFileWithBase(d.logger, "/a.txt", "a.txt", remoteStat(p.size.Load(), theirs), -1))
		p.noPush.Store(false)
		if looked {
			readStart(t, d)
			fillEnds(t, fileOf(d))
		}
		require.Zero(t, offers.count(), "the friend's own version went back to it")
		copies, _ := conflictCopies(t, filepath.Dir(path))
		require.Len(t, copies, 1)

		fh = openAs(t, d, os.O_RDWR)
		require.Equal(t, 4, d.Write("/a.txt", []byte("next"), 0, fh))
		require.Equal(t, 0, d.Release("/a.txt", fh))
		want := p.text(2, 0, p.size.Load())
		copy(want, "next")
		offers.requireOnly(t, want)
		require.Equal(t, []int64{theirs.UnixNano()}, offers.bases(), "the next edit is one of the friend's version")
	}
}

// A program has the file open and wrote to it when the friend's newer version comes.
// What it writes after that is still an edit of the old version, so that the friend
// keeps its own version beside it. A program that opens the file later edits the new
// one.
func TestFriendsEdit_UnderAnOpenFile(t *testing.T) {
	d, path := lateDir(t, promptFriend(4096))
	offers := offersOf(t, d, path)
	fh := openAs(t, d, os.O_RDWR)
	require.Equal(t, 4, d.Write("/a.txt", []byte("mine"), 0, fh))
	theirs := time.Now().Add(time.Hour)
	require.NoError(t, d.EditRemoteFileWithBase(d.logger, "/a.txt", "a.txt", remoteStat(4096, theirs), lateFriendSaved.UnixNano()))
	require.Equal(t, 4, d.Write("/a.txt", []byte("more"), 100, fh))
	require.Equal(t, 0, d.Release("/a.txt", fh))
	require.Equal(t, []int64{lateFriendSaved.UnixNano()}, offers.bases())

	theirs = theirs.Add(time.Hour)
	fh = openAs(t, d, os.O_RDWR)
	require.Equal(t, 4, d.Write("/a.txt", []byte("mine"), 0, fh))
	require.NoError(t, d.EditRemoteFileWithBase(d.logger, "/a.txt", "a.txt", remoteStat(4096, theirs), lateFriendSaved.UnixNano()))
	require.Equal(t, 0, d.Release("/a.txt", fh))
	require.Equal(t, 1, offers.count(), "nothing was written after the friend's version")
	fh = openAs(t, d, os.O_RDWR)
	require.Equal(t, 4, d.Write("/a.txt", []byte("next"), 0, fh))
	require.Equal(t, 0, d.Release("/a.txt", fh))
	require.Equal(t, []int64{lateFriendSaved.UnixNano(), theirs.UnixNano()}, offers.bases())
}

// offerLog keeps, for each time that the friend was told of a.txt, what the disk held
// then, the length told and the version the edit starts from.
type offerLog struct {
	mu         sync.Mutex
	disk       [][]byte
	size, base []int64
}

func offersOf(t *testing.T, d *Dir, path string) *offerLog {
	t.Helper()
	o := &offerLog{}
	d.SetOnLocalChange(func(ev types.FileEvent) {
		if ev.Path != "/a.txt" || ev.Attr == nil || ev.Action != types.AddFile && ev.Action != types.EditFile {
			return
		}
		b, _ := os.ReadFile(path)
		o.mu.Lock()
		defer o.mu.Unlock()
		o.disk, o.size, o.base = append(o.disk, b), append(o.size, ev.Attr.Size), append(o.base, ev.BaseMtimeNs)
	})
	return o
}

func (o *offerLog) clear() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.disk, o.size, o.base = nil, nil, nil
}

func (o *offerLog) bases() []int64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.base)
}

func (o *offerLog) count() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.size)
}

// requireOnly waits for an offer, and wants want in every one.
func (o *offerLog) requireOnly(t *testing.T, want []byte) {
	t.Helper()
	testkit.Eventually(t, 10*time.Second, time.Millisecond, func() bool { return o.count() > 0 }, "the friend to be told")
	o.mu.Lock()
	defer o.mu.Unlock()
	for i := range o.size {
		require.Equal(t, int64(len(want)), o.size[i], "the length told")
		require.Equal(t, len(want), len(o.disk[i]), "the length on disk")
		require.True(t, bytes.Equal(want, o.disk[i]), "the bytes on disk when the friend was told")
	}
}

// A program gives a file of the friend's another length without having read it
// whole: a tag editor, a database. The friend is told of it once every byte that
// stays is here. Told at once, it took the holes as content, and its own file had
// zeros (2026-12-30).
func TestNewLengthOfAnUnreadFile(t *testing.T) {
	const size, cut = int64(6 << 20), int64(2<<20 + 100)
	type step func(t *testing.T, d *Dir, fh uint64)
	read := func(t *testing.T, d *Dir, fh uint64) {
		require.Equal(t, 4096, d.Read("/a.txt", make([]byte, 4096), 0, fh))
	}
	write := func(t *testing.T, d *Dir, fh uint64) {
		require.Equal(t, 4, d.Write("/a.txt", []byte("mine"), 0, fh))
	}
	length := func(n int64) step {
		return func(t *testing.T, d *Dir, fh uint64) { require.Equal(t, 0, d.Truncate("/a.txt", n, fh)) }
	}
	for _, tc := range []struct {
		name   string
		steps  []step
		size   int64
		zeros  int64 // the end is zeros from here on; 0: from the end of the friend's
		wrote  bool
		byName bool
	}{
		{name: "cut", steps: []step{length(cut)}, size: cut},
		{name: "read, cut", steps: []step{read, length(cut)}, size: cut},
		{name: "read, write, cut", steps: []step{read, write, length(cut)}, size: cut, wrote: true},
		{name: "cut, write", steps: []step{length(cut), write}, size: cut, wrote: true},
		{name: "cut twice", steps: []step{length(4 << 20), length(cut)}, size: cut},
		{name: "cut inside the first chunk", steps: []step{length(100)}, size: 100},
		{name: "longer", steps: []step{length(8 << 20)}, size: 8 << 20},
		{name: "read, longer, write", steps: []step{read, length(8<<20 + 5), write}, size: 8<<20 + 5, wrote: true},
		{name: "cut, longer again", steps: []step{length(cut), length(3 << 20)}, size: 3 << 20, zeros: cut},
		{name: "cut by name", size: cut, byName: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := promptFriend(size)
			d, path := lateDir(t, p)
			d.ReadAheadWindowBlocks = 1 // small fetches, as in the app
			offers := offersOf(t, d, path)
			if tc.byName {
				require.Equal(t, 0, d.Truncate("/a.txt", tc.size, ^uint64(0)))
			} else {
				fh := openAs(t, d, os.O_RDWR)
				for _, s := range tc.steps {
					s(t, d, fh)
				}
				require.Zero(t, offers.count(), "told before the close")
				buf := make([]byte, tc.size)
				require.Equal(t, len(buf), d.Read("/a.txt", buf, 0, fh), "a read of the whole file")
				require.Equal(t, 0, d.Release("/a.txt", fh))
			}
			want := make([]byte, tc.size)
			copy(want, p.text(1, 0, size))
			if tc.zeros > 0 {
				clear(want[tc.zeros:])
			}
			if tc.wrote {
				copy(want, "mine")
			}
			offers.requireOnly(t, want)
			fillEnds(t, fileOf(d))
			requireOnDisk(t, path, string(want))
			require.False(t, writeNeedsFill(fileOf(d)))
		})
	}
}

// The same for a file that was read whole. It is this side's from then on: the part
// that a growth adds is zeros, and nobody asks the friend for it.
func TestNewLengthOfAReadFile(t *testing.T) {
	const size, longer = 600 << 10, 2 << 20
	p := promptFriend(size)
	d, _ := lateDir(t, p)
	fh := openAs(t, d, os.O_RDWR)
	require.Equal(t, size, d.Read("/a.txt", make([]byte, size), 0, fh))
	fileOf(d).CacheWg.Wait()
	require.Equal(t, 0, d.Truncate("/a.txt", longer, fh))
	got := make([]byte, longer)
	require.Equal(t, longer, d.Read("/a.txt", got, 0, fh))
	want := make([]byte, longer)
	copy(want, p.text(1, 0, size))
	require.True(t, bytes.Equal(want, got))
}

// The missing chunks of an edited file are on their way when a program cuts it.
// The file keeps the new length, and the friend is told of it.
func TestNewLength_WhileTheRestIsOnItsWay(t *testing.T) {
	const cut = int64(4<<20 + 100)
	p := newLateFriend(6 << 20)
	p.held.Store(true)
	d, path := lateDir(t, p)
	d.ReadAheadWindowBlocks = 1
	offers := offersOf(t, d, path)
	fh := openAs(t, d, os.O_RDWR)
	require.Equal(t, 4, d.Write("/a.txt", []byte("mine"), 0, fh))
	p.held.Store(false) // hold back the push that the close asks for
	require.Equal(t, 0, d.Release("/a.txt", fh))
	<-p.asked
	fh = openAs(t, d, os.O_RDWR)
	require.Equal(t, 0, d.Truncate("/a.txt", cut, fh))
	require.Equal(t, 0, d.Release("/a.txt", fh))
	close(p.answer)
	want := p.text(1, 0, cut)
	copy(want, "mine")
	offers.requireOnly(t, want)
	requireOnDisk(t, path, string(want))
}

// The program ends before the missing chunks of a cut file are here, or is killed with
// the file open. After a restart the cut is still there, and the friend is told of it.
func TestNewLength_SurvivesARestart(t *testing.T) {
	const cut = int64(4<<20 + 100)
	for _, killed := range []bool{false, true} {
		p := promptFriend(6 << 20)
		p.noPush.Store(true)
		d, path := lateDir(t, p)
		d.ReadAheadWindowBlocks = 1
		offers := offersOf(t, d, path)
		readStart(t, d)
		fh := openAs(t, d, os.O_RDWR)
		require.Equal(t, 0, d.Truncate("/a.txt", cut, fh))
		if !killed {
			require.Equal(t, 0, d.Release("/a.txt", fh))
			fillEnds(t, fileOf(d))
		}
		require.Zero(t, offers.count(), "told with chunks missing")

		p.noPush.Store(false)
		again, _ := newDirOver(t, filepath.Dir(path), p)
		offers = offersOf(t, again, path)
		require.NoError(t, again.AddRemoteFile(again.logger, "/a.txt", "a.txt", remoteStat(p.size.Load(), lateFriendSaved)))
		offers.requireOnly(t, p.text(1, 0, cut))
	}
}

// The friend saves a shorter version while a cut fetches the last chunk that stays.
// The cut then applies to the new version, and all of it reaches the friend.
func TestNewLength_WhenTheFriendSavesMeanwhile(t *testing.T) {
	const cut = int64(5 << 20)
	p := newLateFriend(6 << 20)
	d, path := lateDir(t, p)
	d.ReadAheadWindowBlocks = 1
	offers := offersOf(t, d, path)
	fh := openAs(t, d, os.O_RDWR)
	rc := -1
	truncate := testkit.Go(func() error {
		rc = d.Truncate("/a.txt", cut, fh)
		return nil
	})
	<-p.asked
	p.version.Store(2)
	shorter := int64(4<<20 + 100)
	p.size.Store(shorter)
	require.NoError(t, d.EditRemoteFile(d.logger, "/a.txt", "a.txt", remoteStat(shorter, time.Now())))
	close(p.answer)
	require.NoError(t, truncate())
	require.Equal(t, 0, rc)
	require.Equal(t, 0, d.Release("/a.txt", fh))
	want := make([]byte, cut)
	copy(want, p.text(2, 0, shorter))
	offers.requireOnly(t, want)
}

// After a restart the record of missing chunks beside a file is that file's own. A
// save that renames a new file over the friend's, or the friend's away, left the old
// record behind: the saved file counted as the friend's old version.
func TestSavedByRename_SurvivesARestart(t *testing.T) {
	const size = 3 << 20
	text := string(bytes.Repeat([]byte("s"), size)) // as long as the friend's
	over := func(t *testing.T, d *Dir) { saveOver(t, d, text) }
	for _, tc := range []struct {
		name string
		read int
		save func(t *testing.T, d *Dir)
	}{
		{name: "a new file over it", read: 4096, save: over},
		{name: "a new file over it, read whole before", read: size, save: over},
		{name: "the old one renamed, a new one made", read: 4096, save: func(t *testing.T, d *Dir) {
			require.Equal(t, 0, d.Rename("/a.txt", "/a.txt~"))
			saveAsNew(t, d, text)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := promptFriend(size)
			d, path := lateDir(t, p)
			d.ReadAheadWindowBlocks = 1
			fh := openAs(t, d, os.O_RDONLY)
			require.Equal(t, tc.read, d.Read("/a.txt", make([]byte, tc.read), 0, fh))
			require.Equal(t, 0, d.Release("/a.txt", fh))
			old := fileOf(d)
			tc.save(t, d)
			old.flushSidecar()        // as its timer does
			d.flushSidecarsOfCopies() // as the end of the program does

			again, _ := lateDirOver(t, filepath.Dir(path), p)
			var st winfuse.Stat_t
			require.Equal(t, 0, again.Getattr("/a.txt", &st, 0))
			buf := make([]byte, size)
			require.Equal(t, size, again.Read("/a.txt", buf, 0, openAs(t, again, os.O_RDONLY)))
			require.True(t, text == string(buf), "a read gets the saved text")
			fileOf(again).CacheWg.Wait()
			requireOnDisk(t, path, text)
			require.True(t, fileOf(again).wroteHere(), "the saved text is this side's")
		})
	}
}

// A copy that is renamed takes the record of its missing chunks along, for the next
// start of the program.
func TestRenamedCopy_KeepsItsRecord(t *testing.T) {
	d, path := lateDir(t, promptFriend(3<<20))
	d.ReadAheadWindowBlocks = 1
	readStart(t, d)
	require.Equal(t, 0, d.Rename("/a.txt", "/b.txt"))
	require.NoFileExists(t, BitmapPath(path))
	require.FileExists(t, BitmapPath(filepath.Join(filepath.Dir(path), "b.txt")))
}

// hashingFriend also tells the fingerprints of its version, so that a new version
// brings only the chunks that differ.
type hashingFriend struct{ *lateFriend }

func (p hashingFriend) GetChunkHashes(_ context.Context, _ string, chunk uint64, start, count uint64) (types.ChunkHashReceiver, error) {
	r := &hashList{next: start}
	for c := start; c < start+count; c++ {
		r.hashes = append(r.hashes, xxh3.Hash(p.text(p.version.Load(), int64(c*chunk), int64(chunk))))
	}
	return r, nil
}

type hashList struct {
	next   uint64
	hashes []uint64
}

func (r *hashList) Recv() (uint64, uint64, error) {
	if len(r.hashes) == 0 {
		return 0, 0, io.EOF
	}
	h, c := r.hashes[0], r.next
	r.hashes, r.next = r.hashes[1:], c+1
	return c, h, nil
}

// A program cuts a file of the friend's and makes it long again: the end is zeros.
// The friend then goes back to its old text. That text comes from the friend: the old
// fingerprints said that it was still here.
func TestCutAndLonger_ThenTheFriendGoesBack(t *testing.T) {
	const size = 40 << 20
	for _, read := range []struct{ from, n int }{{0, size}, {20 << 20, 1 << 20}} { // whole, and with chunks missing
		p := promptFriend(size)
		d, path := lateDir(t, p)
		d.SetStreamProvider(func() types.FileStreamProvider { return hashingFriend{p} })
		fh := openAs(t, d, os.O_RDWR)
		require.Equal(t, read.n, d.Read("/a.txt", make([]byte, read.n), int64(read.from), fh))
		fileOf(d).CacheWg.Wait()
		require.Equal(t, 0, d.Truncate("/a.txt", 17<<20+100, fh))
		require.Equal(t, 0, d.Truncate("/a.txt", size, fh))
		require.Equal(t, 0, d.Release("/a.txt", fh))

		require.NoError(t, d.EditRemoteFileWithBase(d.logger, "/a.txt", "a.txt", remoteStat(size, time.Now().Add(time.Hour)), time.Now().Add(time.Minute).UnixNano()))
		got := make([]byte, size)
		require.Equal(t, size, d.Read("/a.txt", got, 0, openAs(t, d, os.O_RDONLY)))
		require.True(t, bytes.Equal(p.text(1, 0, size), got))
		fileOf(d).CacheWg.Wait()
		requireOnDisk(t, path, string(p.text(1, 0, size)))
	}
}
