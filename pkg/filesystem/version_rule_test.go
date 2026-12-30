//go:build !android

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: The rule for two versions of one name, and what it protects: a file of
// ABOUTME: this side is never lost to a friend's file of the same name.

package filesystem

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
	"github.com/stretchr/testify/require"
)

func TestJudge(t *testing.T) {
	const old, held, newer = int64(100), int64(200), int64(300)
	for _, tc := range []struct {
		name                    string
		own                     bool
		disk, remote, announced int64
		incoming, base          int64
		peerWinsTies            bool
		wantWins, wantConflict  bool
	}{
		{name: "a newer version of the friend's own file", disk: newer + 1, remote: held, incoming: newer, wantWins: true},
		{name: "its old version again", remote: held, incoming: old},
		{name: "its version again, by redelivery", remote: held, incoming: held, peerWinsTies: true},
		{name: "older than a write here", own: true, disk: held, remote: old, incoming: held - 1, base: -1},
		{name: "newer, made from the version here", own: true, disk: held, announced: held, incoming: newer, base: held, wantWins: true},
		{name: "newer, made from an older one", own: true, disk: held, remote: old, announced: held, incoming: newer, base: old, wantWins: true, wantConflict: true},
		{name: "newer, made without a look", own: true, disk: held, announced: held, incoming: newer, base: -1, wantWins: true, wantConflict: true},
		{name: "newer, base unknown, version here announced", own: true, disk: held, announced: held, incoming: newer, wantWins: true},
		{name: "newer, base unknown, version here never announced", own: true, disk: held, announced: old, incoming: newer, wantWins: true, wantConflict: true},
		{name: "the same stamp, this side wins ties", own: true, disk: held, incoming: held, base: -1},
		{name: "the same stamp, the friend wins ties", own: true, disk: held, incoming: held, base: -1, peerWinsTies: true, wantWins: true, wantConflict: true},
		{name: "a write here, sent back by the friend", own: true, disk: held, announced: held, incoming: held, base: held, peerWinsTies: true},
		{name: "the same, base unknown", own: true, disk: held, announced: held, incoming: held, peerWinsTies: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newTestDir(t.TempDir())
			d.TieBreakPeerWins.Store(tc.peerWinsTies)
			f := &File{LocalNewer: tc.own, RemoteMtimeNs: tc.remote, LastAnnouncedMtimeNs: tc.announced, stat: remoteStat(1, time.Unix(0, tc.disk))}
			v := d.judge(f, tc.incoming, tc.base)
			require.Equal(t, tc.wantWins, v.wins)
			require.Equal(t, tc.wantConflict, v.conflict)
		})
	}
}

// The person's own big.bin is in the folder from before a restart, and a friend
// shares one of the same name. Newer or older, looked at before or not, with a
// base or without one: the person's bytes are on the disk afterwards. Before, the
// first read of the friend's file wrote over them (2026-12-29).
func TestOwnFile_IsNeverLostToAFriendsFileOfTheSameName(t *testing.T) {
	const mine = "written by me"
	for _, theirs := range []struct {
		name string
		age  time.Duration
	}{{"older", -time.Hour}, {"newer", time.Hour}} {
		for _, looked := range []bool{false, true} {
			for _, base := range []int64{-1, 0} {
				d, save := ownFileFromBefore(t, mine)
				if looked {
					require.Equal(t, 0, d.Getattr("/big.bin", &winfuse.Stat_t{}, 0))
				}
				require.NoError(t, d.AddRemoteFileWithBase(d.logger, "/big.bin", "big.bin", remoteStat(64*1024, time.Now().Add(theirs.age)), base))
				fi := &winfuse.FileInfo_t{Flags: os.O_RDONLY}
				require.Equal(t, 0, d.OpenEx("/big.bin", fi))
				buf := make([]byte, 4096)
				n := d.Read("/big.bin", buf, 0, fi.Fh)
				require.Equal(t, 0, d.Release("/big.bin", fi.Fh))

				msg := []any{"%s, looked at before: %v, base %d", theirs.name, looked, base}
				copies, _ := conflictCopies(t, save)
				if theirs.age < 0 {
					require.Equal(t, mine, string(buf[:n]), msg...)
					require.Empty(t, copies, msg...)
					continue
				}
				require.Equal(t, "right", verdict(n, buf, 0), msg...)
				require.Len(t, copies, 1, msg...)
				kept, err := os.ReadFile(filepath.Join(save, copies[0]))
				require.NoError(t, err)
				require.Equal(t, mine, string(kept), msg...)
			}
		}
	}
}

func ownFileFromBefore(t *testing.T, content string) (d *Dir, save string) {
	t.Helper()
	_, _, prov, _ := newFillDir(t, 64*1024)
	save = t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(save, "big.bin"), []byte(content), 0o600))
	d = newTestDir(save)
	d.SetCtx(t.Context())
	d.SetStreamProvider(func() types.FileStreamProvider { return prov })
	return d, save
}

// A program killed right after it opened a friend's file leaves a copy without
// its mark, of the full size and empty. That is no file of this side: the friend's
// bytes come in.
func TestOwnFile_ACopyLeftByAKilledProgramIsNotOne(t *testing.T) {
	d, save := ownFileFromBefore(t, "")
	require.NoError(t, os.Truncate(filepath.Join(save, "big.bin"), 64*1024))
	require.NoError(t, d.AddRemoteFileWithBase(d.logger, "/big.bin", "big.bin", remoteStat(64*1024, time.Now().Add(-time.Hour)), -1))
	fi := &winfuse.FileInfo_t{Flags: os.O_RDONLY}
	require.Equal(t, 0, d.OpenEx("/big.bin", fi))
	buf := make([]byte, 4096)
	require.Equal(t, "right", verdict(d.Read("/big.bin", buf, 0, fi.Fh), buf, 0))
	require.Equal(t, 0, d.Release("/big.bin", fi.Fh))
	copies, _ := conflictCopies(t, save)
	require.Empty(t, copies)
}
