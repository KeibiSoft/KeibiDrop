// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package filesystem

import (
	"os"
	"testing"
	"time"

	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/stretchr/testify/require"
)

// A write, then a truncate to the same size. The truncate changes no bytes, so
// it must not lower the identity below the write's stamp; a crossing friend
// edit then keeps the local bytes as a conflict copy.
func TestEdit_BehindClockSameSizeTruncateKeepsTheIdentity(t *testing.T) {
	const content = "the friend's version"
	d, _ := newConflictTestDir(t)
	f := seedLocalFile(t, d, "/doc.txt", content)
	friend := time.Now().Add(time.Minute).UnixNano()
	holdFriendVersion(f, friend)

	fi := &winfuse.FileInfo_t{Flags: os.O_WRONLY}
	require.Equal(t, 0, d.OpenEx("/doc.txt", fi))
	require.Equal(t, 2, d.Write("/doc.txt", []byte("v2"), 0, fi.Fh))
	written := localIdentity(f)
	require.Greater(t, written, friend)
	require.Equal(t, 0, d.Truncate("/doc.txt", int64(len(content)), fi.Fh))
	require.GreaterOrEqual(t, localIdentity(f), written, "a truncate to the same size never lowers the identity")

	// The friend edits its own version before this edit reaches it.
	st := remoteStat(5, time.Unix(0, friend).Add(time.Second))
	require.NoError(t, d.EditRemoteFileWithBase(nopLogger(), "/doc.txt", "doc.txt", st, friend))
	require.Len(t, conflictSiblings(t, d.LocalDownloadFolder), 1, "the local edit survives as a conflict copy")
	require.Equal(t, 0, d.Release("/doc.txt", fi.Fh))
}
