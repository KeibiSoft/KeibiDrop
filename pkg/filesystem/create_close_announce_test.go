// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package filesystem

import (
	"syscall"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
	"github.com/stretchr/testify/require"
)

// FSKit's create closes the new file at once; the writes come through a later
// open, whose close announces the file. The first close's delayed announce must
// not send it twice, and goes out when no later announce comes.
func TestCreateClose_DelayedAnnounceOnlyWhenNothingNewer(t *testing.T) {
	// The settle delay stays well above the write below, so the first close's
	// checks run after the second close.
	settle, step := copySettleDelay, copySettleStep
	copySettleDelay, copySettleStep = 200*time.Millisecond, time.Millisecond
	t.Cleanup(func() { copySettleDelay, copySettleStep = settle, step })

	written, writtenEvents := newConflictTestDir(t)
	fi := &winfuse.FileInfo_t{}
	require.Equal(t, 0, written.CreateEx("/edit.txt", 0o644, fi))
	require.Equal(t, 0, written.Release("/edit.txt", fi.Fh)) // keibifs on FSKit
	w := &winfuse.FileInfo_t{Flags: syscall.O_RDWR}
	require.Equal(t, 0, written.OpenEx("/edit.txt", w))
	writeAndClose(t, written, "/edit.txt", w, "line 01\n")

	empty, emptyEvents := newConflictTestDir(t)
	fe := &winfuse.FileInfo_t{}
	require.Equal(t, 0, empty.CreateEx("/new.txt", 0o644, fe))
	require.Equal(t, 0, empty.Release("/new.txt", fe.Fh))

	// Both delayed checks run on one schedule and the written file's started
	// first, so it has decided once the empty file's announce is out.
	testkit.Eventually(t, 5*time.Second, 2*time.Millisecond, func() bool {
		return len(marksOf(emptyEvents(), "/new.txt")) > 0
	}, "the empty file's delayed announce")
	require.Equal(t, []mark{{types.AddFile, true, false}}, marksOf(writtenEvents(), "/edit.txt"),
		"one announce: the delayed one must not repeat the write's")
	require.Equal(t, []mark{{types.AddFile, true, false}}, marksOf(emptyEvents(), "/new.txt"),
		"a close with nothing after it still announces once")
}
