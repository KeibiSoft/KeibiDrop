//go:build !android && !windows

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// The edges of a handle held while ClearFiles empties the handle table:
// its releases, a second disconnect, files with no holes, and every other way a
// read could answer zeros or an early end while the friend is away.

package filesystem

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
	"github.com/stretchr/testify/require"
)

const heldSize = int64(32 * 1048576)

type heldRig struct {
	t     *testing.T
	d     *Dir
	fs    *FS
	save  string
	prov  *fillProvider
	mtime time.Time
}

func newHeldRig(t *testing.T) *heldRig {
	t.Helper()
	d, save, prov, _ := newFillDir(t, heldSize)
	fs := NewFS(nopLogger())
	fs.root.Store(d)
	r := &heldRig{t: t, d: d, fs: fs, save: save, prov: prov, mtime: time.Now().Add(-time.Hour)}
	return r
}

func (r *heldRig) open(flags int) uint64 {
	r.t.Helper()
	fi := &winfuse.FileInfo_t{Flags: flags}
	require.Equal(r.t, 0, r.d.OpenEx("/big.bin", fi))
	return fi.Fh
}

func (r *heldRig) read(fh uint64, off int64) string {
	buf := make([]byte, 65536)
	return verdict(r.d.Read("/big.bin", buf, off, fh), buf, off)
}

// landed waits for the cache writes behind the reads so far.
func (r *heldRig) landed() {
	r.d.RemoteFilesLock.RLock()
	f := r.d.RemoteFiles["/big.bin"]
	r.d.RemoteFilesLock.RUnlock()
	f.CacheWg.Wait()
}

// leave is what a session with another friend does to the files. Until 2026-12-29
// the desktop app did it on every disconnect.
func (r *heldRig) leave() {
	r.d.SetStreamProvider(func() types.FileStreamProvider { return nil })
	r.fs.ClearFiles()
}

func (r *heldRig) comeBack() {
	r.t.Helper()
	r.d.SetStreamProvider(func() types.FileStreamProvider { return r.prov })
	require.NoError(r.t, r.d.AddRemoteFile(r.d.logger, "/big.bin", "big.bin", remoteStat(heldSize, r.mtime)))
}

// requireAllClosed: no handle, no remembered handle and no count is left, so a
// later close announces edits and the descriptors are gone.
func (r *heldRig) requireAllClosed() {
	r.t.Helper()
	r.d.OpenMapLock.RLock()
	handles, held := len(r.d.OpenFileHandlers), len(r.d.heldHandles)
	r.d.OpenMapLock.RUnlock()
	require.Zero(r.t, handles, "handles left in the table")
	require.Zero(r.t, held, "held handles left")
	r.d.AfmLock.RLock()
	f := r.d.AllFileMap["/big.bin"]
	r.d.AfmLock.RUnlock()
	if f != nil {
		require.Zero(r.t, f.openFileCounter.CountOpenDescriptors(), "open count left")
	}
}

func TestHeldHandle_EveryReleaseIsCounted(t *testing.T) {
	r := newHeldRig(t)
	first, second := r.open(os.O_RDONLY), r.open(os.O_RDONLY)
	require.Equal(t, first, second, "precondition: two opens share one handle")
	require.Equal(t, "right", r.read(first, 0))

	r.leave()
	r.comeBack()
	require.Equal(t, "right", r.read(first, 8<<20))
	fresh := r.open(os.O_RDONLY)

	require.Equal(t, 0, r.d.Release("/big.bin", first))
	require.Equal(t, "right", r.read(first, 16<<20), "one program closed, the other still reads")
	require.Equal(t, 0, r.d.Release("/big.bin", first))
	require.Equal(t, "right", r.read(fresh, 24<<20), "the new open outlives the held handle")
	require.Equal(t, 0, r.d.Release("/big.bin", fresh))
	r.requireAllClosed()
}

func TestHeldHandle_ReleasedWithoutARead(t *testing.T) {
	r := newHeldRig(t)
	fh := r.open(os.O_RDONLY)
	r.leave()
	require.Equal(t, 0, r.d.Release("/big.bin", fh))
	r.requireAllClosed()
}

func TestHeldHandle_TwoDisconnects(t *testing.T) {
	r := newHeldRig(t)
	fh := r.open(os.O_RDONLY)
	require.Equal(t, "right", r.read(fh, 0))
	for i := range int64(3) {
		r.leave()
		require.Equal(t, "error", r.read(fh, (4+8*i)<<20), "away, round %d", i)
		r.comeBack()
		require.Equal(t, "right", r.read(fh, (4+8*i)<<20), "back, round %d", i)
	}
	require.Equal(t, 0, r.d.Release("/big.bin", fh))
	r.requireAllClosed()
}

// An edit after the held handle closed must still be announced: a count left
// behind would keep the last close from ever coming.
func TestHeldHandle_ALaterEditIsAnnounced(t *testing.T) {
	r := newHeldRig(t)
	var adds atomic.Int32
	r.d.SetOnLocalChange(func(ev types.FileEvent) {
		if ev.Action == types.AddFile || ev.Action == types.EditFile {
			adds.Add(1)
		}
	})
	fh := r.open(os.O_RDONLY)
	require.Equal(t, "right", r.read(fh, 0))
	r.leave()
	r.comeBack()
	require.Equal(t, "right", r.read(fh, 8<<20))
	require.Equal(t, 0, r.d.Release("/big.bin", fh))
	require.Zero(t, adds.Load(), "reading must announce nothing")

	w := r.open(os.O_RDWR)
	require.Equal(t, 4, r.d.Write("/big.bin", []byte("EDIT"), 0, w))
	require.Equal(t, 0, r.d.Release("/big.bin", w))
	require.Eventually(t, func() bool { return adds.Load() > 0 }, 20*time.Second, 20*time.Millisecond)
}

// A disconnect right after the open: the copy has its full size and no chunk,
// and no landing has scheduled a sidecar. It must not pass for a local file.
func TestHeldHandle_DisconnectBeforeTheFirstChunk(t *testing.T) {
	r := newHeldRig(t)
	fh := r.open(os.O_RDONLY)
	st, err := os.Stat(filepath.Join(r.save, "big.bin"))
	require.NoError(t, err)
	require.Equal(t, heldSize, st.Size(), "precondition: the open made the copy at full size")
	r.leave()

	require.Equal(t, "error", r.read(fh, 0), "the held handle")
	fresh := r.open(os.O_RDONLY)
	require.Equal(t, "error", r.read(fresh, 0), "a new open while the friend is away")
	r.comeBack()
	require.Equal(t, "right", r.read(fh, 0))
	require.Equal(t, "right", r.read(fresh, 8<<20))
}

// Files with no holes read on through a held handle, friend or not.
func TestHeldHandle_WholeFilesStayReadable(t *testing.T) {
	r := newHeldRig(t)
	want := []byte("a file of this side")
	require.NoError(t, os.WriteFile(filepath.Join(r.save, "mine.txt"), want, 0o644))
	mine := &winfuse.FileInfo_t{Flags: os.O_RDONLY}
	require.Equal(t, 0, r.d.OpenEx("/mine.txt", mine))

	fh := r.open(os.O_RDONLY)
	for off := int64(0); off < heldSize; off += 65536 {
		require.Equal(t, "right", r.read(fh, off))
	}
	r.d.RemoteFilesLock.RLock()
	f := r.d.RemoteFiles["/big.bin"]
	r.d.RemoteFilesLock.RUnlock()
	f.CacheWg.Wait()
	require.True(t, f.Bitmap.IsComplete(), "precondition: the whole copy landed")

	r.leave()
	buf := make([]byte, 64)
	n := r.d.Read("/mine.txt", buf, 0, mine.Fh)
	require.Equal(t, len(want), n)
	require.Equal(t, want, buf[:n])
	for _, off := range []int64{0, 10 << 20, heldSize - 65536} {
		require.Equal(t, "right", r.read(fh, off))
	}
	require.Equal(t, 0, r.d.Read("/big.bin", buf, heldSize, fh), "the end of the file is still the end")
}

// The raw read of a handle nobody remembers (WinFsp, a read after the release)
// serves what the sidecar marks and refuses the rest.
func TestUnknownHandle_NeverServesAHole(t *testing.T) {
	r := newHeldRig(t)
	fh := r.open(os.O_RDONLY)
	require.Equal(t, "right", r.read(fh, 0))
	require.Equal(t, "error", r.read(4242, 20<<20), "known file, hole")
	r.landed()
	r.leave()
	require.Equal(t, "error", r.read(4242, 20<<20), "sidecar alone, hole")
	require.Equal(t, "right", r.read(4242, 0), "sidecar alone, a part that is here")
}

// parkedProvider parks every fetch until its context ends.
type parkedProvider struct{ entered chan struct{} }

func (p *parkedProvider) OpenRemoteFile(context.Context, uint64, string) (types.RemoteFileStream, error) {
	return p, nil
}
func (p *parkedProvider) StreamFile(context.Context, string, uint64) (types.StreamFileReceiver, error) {
	return nil, context.Canceled
}
func (p *parkedProvider) ReadAt(ctx context.Context, _ int64, _ int64) ([]byte, error) {
	select {
	case p.entered <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return nil, ctx.Err()
}
func (p *parkedProvider) Close() error { return nil }

// A read that waits for the friend when the disconnect cancels it ends with an
// error. It returned 0: the end of the file, and zeros on macFUSE.
func TestRead_CancelledByADisconnectIsAnError(t *testing.T) {
	r := newHeldRig(t)
	stuck := &parkedProvider{entered: make(chan struct{}, 1)}
	r.d.SetStreamProvider(func() types.FileStreamProvider { return stuck })
	ctx, cancel := context.WithCancel(context.Background())
	r.d.SetCtx(ctx)
	fh := r.open(os.O_RDONLY)
	leader, joined := make(chan string, 1), make(chan string, 1)
	go func() { leader <- r.read(fh, 0) }()
	<-stuck.entered
	go func() { joined <- r.read(fh, 65536) }() // waits on the first one's fetch
	time.Sleep(50 * time.Millisecond)
	cancel()
	require.Equal(t, "error", <-leader)
	require.Equal(t, "error", <-joined)
}

// A node that restarted answers "not found" until it has listed its files. A
// copy with chunks in it did not end there.
func TestRead_NotFoundOnAPartialCopyIsAnError(t *testing.T) {
	r := newHeldRig(t)
	fh := r.open(os.O_RDONLY)
	require.Equal(t, "right", r.read(fh, 0))
	r.leave()
	r.d.SetStreamProvider(func() types.FileStreamProvider {
		return &errorProvider{err: types.ErrRemoteFileNotFound}
	})
	require.Equal(t, "error", r.read(fh, 20<<20))
	r.comeBack()
	require.Equal(t, "right", r.read(fh, 20<<20))
}

// Readers keep reading while the friend leaves and comes back. Every answer is
// right or an error, and nothing is left when they close.
func TestHeldHandle_ReadersAcrossManyDisconnects(t *testing.T) {
	r := newHeldRig(t)
	var stop atomic.Bool
	var bad, right atomic.Int64
	var readers sync.WaitGroup
	for w := range int64(4) {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for i := w; !stop.Load(); i++ {
				fi := &winfuse.FileInfo_t{Flags: os.O_RDONLY}
				if r.d.OpenEx("/big.bin", fi) != 0 {
					time.Sleep(time.Millisecond)
					continue
				}
				for k := range int64(20) {
					switch v := r.read(fi.Fh, ((i*37+k*13)%500)*65536); v {
					case "right":
						right.Add(1)
					case "error":
						time.Sleep(time.Millisecond)
					default:
						bad.Add(1)
						t.Errorf("a read came back as %q", v)
					}
				}
				r.d.Release("/big.bin", fi.Fh)
			}
		}()
	}
	for range 25 {
		time.Sleep(20 * time.Millisecond)
		r.leave()
		time.Sleep(5 * time.Millisecond)
		r.comeBack()
	}
	time.Sleep(100 * time.Millisecond)
	stop.Store(true)
	readers.Wait()
	require.Zero(t, bad.Load())
	require.Positive(t, right.Load())
	r.requireAllClosed()

	disk, err := os.ReadFile(filepath.Join(r.save, "big.bin"))
	require.NoError(t, err)
	bm, _, err := LoadSidecar(BitmapPath(filepath.Join(r.save, "big.bin")), heldSize)
	require.NoError(t, err)
	for c := range bm.Total() {
		if !bm.Has(c) {
			continue
		}
		from := int64(c) * ChunkSize
		got := disk[from:min(from+ChunkSize, heldSize)]
		want := make([]byte, len(got))
		for i := range want {
			want[i] = fillByte(from + int64(i))
		}
		require.True(t, bytes.Equal(got, want), "the sidecar marks chunk %d but the copy has other bytes", c)
	}
}

// A handle that a program still holds from Bob's session gets no bytes of
// Carol's file of the same name.
func TestFriendScope_AnOldHandleReadsNothingOfTheNewFriends(t *testing.T) {
	r := newHeldRig(t)
	r.d.setFriend(bobTag)
	r.d.RemoteFiles["/big.bin"].friend = bobTag
	fh := r.open(os.O_RDONLY)
	require.Equal(t, "right", r.read(fh, 0))
	r.landed()

	require.Empty(t, r.fs.EnsurePeerScope("bob", bobTag))
	require.Equal(t, "bob", r.fs.EnsurePeerScope("carol", carolTag))
	require.Equal(t, "error", r.read(fh, 0), "Bob's file is not in Carol's session")
	require.Equal(t, 0, r.d.Release("/big.bin", fh))
}
