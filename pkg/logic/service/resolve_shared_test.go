// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package service

import (
	"testing"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
	synctracker "github.com/KeibiSoft/KeibiDrop/pkg/sync-tracker"
	"github.com/stretchr/testify/require"
)

// When this side holds the peer's own version under a name it also shares a
// file of its own under, the peer gets the shared file, never its own bytes.
func TestResolveFUSEPath_ServesOwnShareNotThePeersCopy(t *testing.T) {
	const own, cache = "/own/x.bin", "/save/x.bin"
	type resolveCase struct {
		name       string
		fuseEntry  bool // AllFileMap holds /x.bin
		peersCopy  bool // it is in RemoteFiles: the peer announced it
		localNewer bool // this side wrote it
		sharedByUs bool // AddFile shared x.bin
		want       string
	}
	cases := []resolveCase{
		{"the peer's copy and our share: ours", true, true, false, true, own},
		{"the peer's copy we wrote: the copy", true, true, true, true, cache},
		{"a local FUSE file and a share of the name: the FUSE file", true, false, false, true, cache},
		{"the peer's copy and no share of ours: the copy", true, true, false, false, cache},
		{"only our share", false, false, false, true, own},
		{"nothing", false, false, false, false, ""},
	}
	testkit.RunTable(t, cases, func(c resolveCase) string { return c.name },
		func(t *testing.T, c resolveCase) error {
			svc := newRenameDiskSinkTestService(t.TempDir())
			root := svc.FS().Root()
			if c.fuseEntry {
				f := &filesystem.File{RealPathOfFile: cache, LocalNewer: c.localNewer}
				root.AllFileMap["/x.bin"] = f
				if c.peersCopy {
					root.RemoteFiles["/x.bin"] = f
				}
			}
			if c.sharedByUs {
				svc.SyncTracker.LocalFiles["x.bin"] = &synctracker.File{RealPathOfFile: own}
			}
			require.Equal(t, c.want, svc.resolveFUSEPath("x.bin"), c.name)
			require.Equal(t, c.want, svc.resolveFUSEPath("/x.bin"), c.name+" (leading /)")
			return nil
		})
}
