// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"path/filepath"
	"testing"

	synctracker "github.com/KeibiSoft/KeibiDrop/pkg/sync-tracker"
	"github.com/stretchr/testify/require"
)

// This side shares its own report.pdf and pulls the friend's, which lands
// beside it under a free name. The share still names this side's own file, or
// the friend would read its own bytes back.
func TestFinalizeDownload_KeepsThisSidesOwnFileOfTheSameName(t *testing.T) {
	kd := newBareKD()
	kd.logger = quietLogger()
	kd.SyncTracker = synctracker.NewSyncTracker()
	dir := t.TempDir()
	own := filepath.Join(dir, "share", "report.pdf")
	pulled := filepath.Join(dir, "inbox", "report (2).pdf")
	kd.SyncTracker.LocalFiles["report.pdf"] = &synctracker.File{Name: "report.pdf", RelativePath: "report.pdf", RealPathOfFile: own}

	kd.finalizeDownload("report.pdf", pulled, synctracker.File{Name: "report.pdf", RelativePath: "report.pdf"})

	require.Equal(t, own, kd.SyncTracker.LocalFiles["report.pdf"].RealPathOfFile, "the share still names this side's own file")
}

// With no file of that name in this side's share, the pulled copy is
// registered as before, and a re-pull to the same path updates it.
func TestFinalizeDownload_RegistersAPullWithNoClashAndUpdatesARepull(t *testing.T) {
	kd := newBareKD()
	kd.logger = quietLogger()
	kd.SyncTracker = synctracker.NewSyncTracker()
	pulled := filepath.Join(t.TempDir(), "notes.txt")

	kd.finalizeDownload("notes.txt", pulled, synctracker.File{Name: "notes.txt", RelativePath: "notes.txt", Size: 1})
	require.Equal(t, pulled, kd.SyncTracker.LocalFiles["notes.txt"].RealPathOfFile)

	kd.finalizeDownload("notes.txt", pulled, synctracker.File{Name: "notes.txt", RelativePath: "notes.txt", Size: 2})
	require.Equal(t, uint64(2), kd.SyncTracker.LocalFiles["notes.txt"].Size, "a re-pull to the same path updates the entry")
}
