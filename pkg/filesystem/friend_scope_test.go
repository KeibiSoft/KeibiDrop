//go:build !android

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: A copy remembers whose file it is: the marks in the sidecar, and
// ABOUTME: what a session with another friend does with a name such a copy holds.

package filesystem

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/stretchr/testify/require"
)

var (
	bobTag   = FriendTag{1, 2, 3}
	carolTag = FriendTag{9, 8, 7}
)

func TestSidecar_KeepsTheFriend(t *testing.T) {
	const size = int64(3 * ChunkSize)
	bm := NewChunkBitmap(size)
	bm.Set(1)
	ledger := NewChunkLedger(size)
	for _, tc := range []struct {
		name string
		meta *SidecarMeta
		want FriendTag
	}{
		{"without a ledger", &SidecarMeta{HeldStamp: 5, Friend: bobTag}, bobTag},
		{"behind a ledger", &SidecarMeta{HeldStamp: 5, Friend: bobTag, Ledger: ledger}, bobTag},
		{"none noted", &SidecarMeta{HeldStamp: 5}, FriendTag{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "x.kdbitmap")
			require.NoError(t, SaveSidecar(p, bm, tc.meta))
			got, meta, err := LoadSidecar(p, size)
			require.NoError(t, err)
			require.Equal(t, tc.want, meta.Friend)
			require.Equal(t, int64(5), meta.HeldStamp)
			require.Equal(t, 1, got.Have())
		})
	}
}

// aFilm is larger than what one read fetches, so one read leaves a part.
const aFilm = int64(40 << 20)

// bobsCopy is a folder that Bob's session left: a copy of his /big.bin with one
// part read, or the whole of it. The run that made it has ended.
func bobsCopy(t *testing.T, size int64, whole bool, mtime time.Time) (save string) {
	t.Helper()
	d, save, _, _ := newFillDir(t, size)
	require.NoError(t, d.AddRemoteFile(d.logger, "/other.txt", "other.txt", remoteStat(10, mtime))) // announced, never read
	d.RemoteFiles = map[string]*File{}
	d.AllFileMap = map[string]*File{}
	d.setFriend(bobTag)
	require.NoError(t, d.AddRemoteFile(d.logger, "/big.bin", "big.bin", remoteStat(size, mtime)))
	var st winfuse.Stat_t
	require.Equal(t, 0, d.Getattr("/big.bin", &st, 0))
	fi := &winfuse.FileInfo_t{Flags: os.O_RDONLY}
	require.Equal(t, 0, d.OpenEx("/big.bin", fi))
	buf := make([]byte, 65536)
	for off := int64(0); off < size; off += int64(len(buf)) {
		require.Equal(t, "right", verdict(d.Read("/big.bin", buf, off, fi.Fh), buf, off))
		if !whole {
			break
		}
	}
	f := d.RemoteFiles["/big.bin"]
	f.CacheWg.Wait()
	require.Equal(t, 0, d.Release("/big.bin", fi.Fh))
	f.flushSidecar()
	require.Equal(t, whole, f.Bitmap.IsComplete())
	return save
}

// session is a new run of this device on save, in a session with the friend tag.
func session(t *testing.T, save string, tag FriendTag) *Dir {
	t.Helper()
	d := newTestDir(save)
	d.SetCtx(t.Context())
	d.setFriend(tag)
	return d
}

func names(t *testing.T, d *Dir) (out []string) {
	t.Helper()
	require.Equal(t, 0, d.Readdir("/", fillCapture(&out), 0, 0))
	return out[2:] // without . and ..
}

func conflictCopies(t *testing.T, save string) (files, sidecars []string) {
	t.Helper()
	entries, err := os.ReadDir(save)
	require.NoError(t, err)
	for _, e := range entries {
		switch {
		case !strings.Contains(e.Name(), ".conflict-"):
		case strings.HasSuffix(e.Name(), ".kdbitmap"):
			sidecars = append(sidecars, e.Name())
		default:
			files = append(files, e.Name())
		}
	}
	return files, sidecars
}

func TestFriendScope_OnlyTheirFriendSeesTheCopies(t *testing.T) {
	const size = aFilm
	mtime := time.Now().Add(-time.Hour)
	for _, whole := range []bool{false, true} {
		save := bobsCopy(t, size, whole, mtime)
		require.NoError(t, os.WriteFile(filepath.Join(save, "mine.txt"), []byte("mine"), 0o600))
		for _, tc := range []struct {
			who   string
			tag   FriendTag
			shows bool
		}{
			{"Bob again", bobTag, true},
			{"Carol", carolTag, false},
			{"a friend without a fixed identity", FriendTag{}, false},
		} {
			d := session(t, save, tc.tag)
			require.Equal(t, tc.shows, contains(names(t, d), "big.bin"), "%s, whole %v: the listing", tc.who, whole)
			require.Contains(t, names(t, d), "mine.txt", "%s: a file of this side stays", tc.who)
			d = session(t, save, tc.tag) // a lookup without a listing before it
			var st winfuse.Stat_t
			want := -winfuse.ENOENT
			if tc.shows {
				want = 0
			}
			require.Equal(t, want, d.Getattr("/big.bin", &st, 0), "%s, whole %v: the lookup", tc.who, whole)
			require.Equal(t, want, d.Getattr("/big.bin", &st, 0), "%s, whole %v: the next lookup", tc.who, whole)
			if !tc.shows {
				// A program that remembers the path opens it, with and without a lookup.
				for _, d := range []*Dir{d, session(t, save, tc.tag)} {
					require.Equal(t, want, d.OpenEx("/big.bin", &winfuse.FileInfo_t{Flags: os.O_RDONLY}), "%s, whole %v: an open", tc.who, whole)
				}
				info, err := os.Stat(filepath.Join(save, "big.bin"))
				require.NoError(t, err)
				require.Equal(t, size, info.Size(), "the copy stays for Bob")
			}
			require.Equal(t, !tc.shows, d.OthersCopy("/big.bin"))
			require.False(t, d.OthersCopy("/mine.txt"))
			require.False(t, d.OthersCopy("/nothing-there"))
		}
	}
}

func contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// Carol announces a file under the name Bob's copy holds, older and smaller than
// his. Before, his version won: her file was refused as stale, or showed his bytes.
func TestFriendScope_AFileOfTheSameNameIsTheNewFriends(t *testing.T) {
	const size = aFilm
	mtime := time.Now().Add(-time.Hour)
	for _, whole := range []bool{false, true} {
		save := bobsCopy(t, size, whole, mtime)
		d := session(t, save, carolTag)
		var st winfuse.Stat_t
		require.Equal(t, -winfuse.ENOENT, d.Getattr("/big.bin", &st, 0))
		require.NoError(t, d.AddRemoteFile(d.logger, "/big.bin", "big.bin", remoteStat(size/2, mtime.Add(-48*time.Hour))))

		f := d.RemoteFiles["/big.bin"]
		require.NotNil(t, f)
		require.Equal(t, size/2, f.stat.Size)
		require.Zero(t, f.Bitmap.Have(), "whole %v: none of Bob's bytes count for Carol's file", whole)
		require.Equal(t, carolTag, f.friend)
		require.Equal(t, 0, d.Getattr("/big.bin", &st, 0))

		files, sidecars := conflictCopies(t, save)
		if !whole {
			require.Empty(t, files, "a part of a file goes: Bob still has it")
			continue
		}
		require.Len(t, files, 1, "a whole copy is kept on the disk")
		require.Len(t, sidecars, 1, "with its mark")
		info, err := os.Stat(filepath.Join(save, files[0]))
		require.NoError(t, err)
		require.Equal(t, size, info.Size())
		require.NotContains(t, names(t, d), files[0], "and stays out of Carol's session")
	}
}

// The very same version announced by somebody else is the same file: nothing is
// fetched again and nothing piles up. A browser is a new friend every time.
func TestFriendScope_TheSameVersionIsKept(t *testing.T) {
	const size = int64(4 << 20)
	mtime := time.Now().Add(-time.Hour)
	save := bobsCopy(t, size, true, mtime)
	for _, tc := range []struct{ tag, owner FriendTag }{{FriendTag{}, bobTag}, {carolTag, carolTag}, {FriendTag{}, carolTag}, {bobTag, bobTag}} {
		d := session(t, save, tc.tag)
		require.NoError(t, d.AddRemoteFile(d.logger, "/big.bin", "big.bin", remoteStat(size, mtime)))
		f := d.RemoteFiles["/big.bin"]
		require.True(t, f.Bitmap.IsComplete())
		require.Equal(t, tc.owner, f.friend, "the copy is the last friend's who can be named")
		f.flushSidecar()
		files, _ := conflictCopies(t, save)
		require.Empty(t, files)
	}
}

// A file the person makes under a name that Bob's hidden copy holds starts
// empty, whichever way the system creates it.
func TestFriendScope_ANewFileUnderAHiddenName(t *testing.T) {
	mtime := time.Now().Add(-time.Hour)
	for _, tc := range []struct {
		name string
		make func(*Dir) (int, uint64)
	}{
		{"create", func(d *Dir) (int, uint64) {
			fi := &winfuse.FileInfo_t{Flags: os.O_CREATE | os.O_RDWR}
			return d.CreateEx("/big.bin", 0o644, fi), fi.Fh
		}},
		{"open with create", func(d *Dir) (int, uint64) {
			fi := &winfuse.FileInfo_t{Flags: os.O_CREATE | os.O_RDWR}
			return d.OpenEx("/big.bin", fi), fi.Fh
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			save := bobsCopy(t, aFilm, false, mtime)
			d := session(t, save, carolTag)
			var st winfuse.Stat_t
			require.Equal(t, -winfuse.ENOENT, d.Getattr("/big.bin", &st, 0)) // the kernel looks first
			rc, fh := tc.make(d)
			require.Equal(t, 0, rc)
			require.Equal(t, 3, d.Write("/big.bin", []byte("new"), 0, fh))
			require.Equal(t, 0, d.Release("/big.bin", fh))
			got, err := os.ReadFile(filepath.Join(save, "big.bin"))
			require.NoError(t, err)
			require.Equal(t, "new", string(got))
			require.NoFileExists(t, filepath.Join(save, "big.bin.kdbitmap"))
		})
	}
	t.Run("rename onto it", func(t *testing.T) {
		save := bobsCopy(t, aFilm, false, mtime)
		require.NoError(t, os.WriteFile(filepath.Join(save, "draft.txt"), []byte("new"), 0o600))
		d := session(t, save, carolTag)
		var st winfuse.Stat_t
		require.Equal(t, 0, d.Getattr("/draft.txt", &st, 0))
		require.Equal(t, 0, d.Rename("/draft.txt", "/big.bin"))
		require.Equal(t, 0, d.Getattr("/big.bin", &st, 0))
		require.EqualValues(t, 3, st.Size)
		require.NoFileExists(t, filepath.Join(save, "big.bin.kdbitmap"))
	})
}

// This side edited Bob's file while he was away and then restarted. His own
// newer version wins the name, and the edit is kept beside it.
func TestFriendScope_AnEditSurvivesTheFriendsNewerVersion(t *testing.T) {
	const size = int64(1 << 20)
	mtime := time.Now().Add(-time.Hour)
	save := bobsCopy(t, size, true, mtime)
	real := filepath.Join(save, "big.bin")
	require.NoError(t, os.WriteFile(real, []byte("edited here"), 0o600))

	d := session(t, save, bobTag)
	d.MarkEditedHere("/big.bin", mtime.UnixNano())
	d.MarkEditedHere("/never-there.txt", 1)
	require.NoError(t, d.AddRemoteFileWithBase(d.logger, "/big.bin", "big.bin", remoteStat(size, mtime), 0))
	got, err := os.ReadFile(real)
	require.NoError(t, err)
	require.Equal(t, "edited here", string(got), "his old version again changes nothing")

	require.NoError(t, d.AddRemoteFileWithBase(d.logger, "/big.bin", "big.bin", remoteStat(size, time.Now().Add(time.Hour)), mtime.UnixNano()))
	files, _ := conflictCopies(t, save)
	require.Len(t, files, 1)
	got, err = os.ReadFile(filepath.Join(save, files[0]))
	require.NoError(t, err)
	require.Equal(t, "edited here", string(got))
}

// A session with another friend clears the last one's files, and not what this
// side wrote: forgotten, its own file under a name the new friend uses would be
// overwritten by the friend's, older or newer (2026-12-29).
func TestFriendScope_ASwitchKeepsWhatThisSideWrote(t *testing.T) {
	const mine = "written here"
	for _, tc := range []struct {
		name      string
		theirs    time.Duration // the age of the new friend's file
		onTop     string
		conflicts int
	}{
		{"the new friend's file is older", -time.Hour, mine, 0},
		{"the new friend's file is newer", time.Hour, "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			save := t.TempDir()
			d := newTestDir(save)
			d.SetCtx(t.Context())
			fs := NewFS(nopLogger())
			fs.root.Store(d)
			fs.EnsurePeerScope("bob", bobTag)
			fi := &winfuse.FileInfo_t{Flags: os.O_CREATE | os.O_RDWR}
			require.Equal(t, 0, d.CreateEx("/notes.txt", 0o644, fi))
			require.Equal(t, len(mine), d.Write("/notes.txt", []byte(mine), 0, fi.Fh))
			require.Equal(t, 0, d.Release("/notes.txt", fi.Fh))
			require.NoError(t, d.AddRemoteFile(d.logger, "/bobs.txt", "bobs.txt", remoteStat(10, time.Now())))

			require.Equal(t, "bob", fs.EnsurePeerScope("carol", carolTag))
			require.NotContains(t, d.AllFileMap, "/bobs.txt")
			// -1: a new file on the friend's side, made without a look at this one.
			require.NoError(t, d.AddRemoteFileWithBase(d.logger, "/notes.txt", "notes.txt", remoteStat(99, time.Now().Add(tc.theirs)), -1))
			files, _ := conflictCopies(t, save)
			require.Len(t, files, tc.conflicts)
			kept := filepath.Join(save, "notes.txt")
			if tc.conflicts > 0 {
				kept = filepath.Join(save, files[0])
			}
			got, err := os.ReadFile(kept)
			require.NoError(t, err)
			require.Equal(t, mine, string(got))
			if tc.conflicts == 0 {
				var st winfuse.Stat_t
				require.Equal(t, 0, d.Getattr("/notes.txt", &st, 0))
				require.EqualValues(t, len(mine), st.Size, "the folder shows this side's file, not the older one")
			}
		})
	}
}
