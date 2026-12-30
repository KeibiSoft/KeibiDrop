// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

//go:build android

package filesystem

import (
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
)

// File is a minimal Android stand-in so Dir.RemoteFiles below can satisfy
// BackfillRemoteFilesIntoFS's map type. Never populated (see RemoteFiles).
type File struct{}

type Dir struct {
	LocalDownloadFolder string

	// RemoteFilesLock and RemoteFiles back BackfillRemoteFilesIntoFS. Every
	// call site guards on Root() != nil first, and Root() is always nil
	// here, so neither field is ever actually touched.
	RemoteFilesLock sync.RWMutex
	RemoteFiles     map[string]*File
}

type FS struct {
	OnLocalChange      func(event types.FileEvent)
	OpenStreamProvider func() types.FileStreamProvider
	OnSlowFetch        func(waited time.Duration)  // Unused on Android (no FUSE). Present so shared setup code compiles.
	OnLowDisk          func(low bool, free uint64) // Unused on Android, as above.
	OnCaseClash        func(path, existing string) // Unused on Android, as above.
	PrefetchOnOpen     bool
	PrefetchAutoMB     int
	ReadAheadWindowMB  int // Unused on Android (no FUSE). Present so shared setup code compiles.
	PushOnWrite        bool
	AutoCache          bool                 // Unused on Android (no FUSE). Present so shared setup code compiles.
	MountReadOnly      bool                 // Unused on Android (no FUSE mount to enforce EROFS). Present so shared setup code compiles.
	PreserveMetadata   bool                 // Unused on Android (no FUSE writer path). Present so shared setup code compiles.
	OnRootReady        func()               // Unused on Android (no mount, so no root). Present so shared setup code compiles.
	LinkRTT            func() time.Duration // Unused on Android (no FUSE warm-up). Present so shared setup code compiles.
	LaneGen            *atomic.Uint64       // Unused on Android (no stream pools). Present so shared setup code compiles.
}

func NewFS(_ *slog.Logger) *FS { return &FS{} }

// Root always returns nil on Android: no FUSE tree exists. Present so shared
// callers compile.
func (fs *FS) Root() *Dir { return nil }

func (fs *FS) Mount(_ string, _ bool, _ string) error { return nil }

func (fs *FS) Unmount() {}

// RefreshCallbacks is a no-op on Android: there is no FUSE Root to re-wire.
func (fs *FS) RefreshCallbacks() {}

// IsMounted always returns false on Android: no FUSE host is ever mounted.
func (fs *FS) IsMounted() bool { return false }

// ClearFiles is a no-op on Android: there are no FUSE file/dir maps to clear.
func (fs *FS) ClearFiles() {}

// CancelInFlight is a no-op on Android: no FUSE prefetch goroutines or
// stream pools exist to cancel.
func (fs *FS) CancelInFlight() {}

// EnsurePeerScope is a no-op on Android: there is no FUSE file cache to
// scope to a peer.
func (fs *FS) EnsurePeerScope(_ string, _ FriendTag) string { return "" }

// Android has no mount, so no copies of a friend's files and no edits of them.
func (d *Dir) OthersCopy(_ string) bool                    { return false }
func (d *Dir) MakeRoom(_ string) error                     { return nil }
func (d *Dir) FriendAnnounced(_ string) bool               { return false }
func (d *Dir) MarkEditedHere(_ string, _ int64)            {}
func (d *Dir) LocalAuthority(_ string) (known, local bool) { return false, false }

// OpenShared behaves like plain os.OpenFile on Android: the Windows
// delete-sharing concern it guards against does not apply here.
func OpenShared(path string, flags int, mode uint32) (*os.File, error) {
	return os.OpenFile(path, flags, os.FileMode(mode))
}

// SetTieBreakPeerWins is a no-op on Android: the tie-break only matters for a mounted tree.
func (fs *FS) SetTieBreakPeerWins(_ bool) {}

// UnsyncedConflictSiblings is empty on Android: conflict siblings exist only on a mount.
func (d *Dir) UnsyncedConflictSiblings() [][2]string { return nil }

// RenameShared is plain os.Rename on Android, for the same reason as OpenShared.
func RenameShared(oldPath, newPath string) error {
	return os.Rename(oldPath, newPath)
}

// PendingAnnounceSuperseded always returns false on Android: every call site
// guards on Root() != nil first, and Root() is always nil here.
func (d *Dir) PendingAnnounceSuperseded(_ string) bool { return false }

// RemovedHere and NoteRemovedWhileAway: Android has no mount, so no remove here.
func (d *Dir) RemovedHere(_ string) (versions [2]int64, size int64, ok bool) {
	return versions, 0, false
}
func (d *Dir) NoteRemovedWhileAway(_ string, _, _ int64) {}

// AddRemoteFileWithBase is a no-op on Android: its only caller,
// BackfillRemoteFilesIntoFS, guards on Root() != nil first, and Root() is
// always nil here.
func (d *Dir) AddRemoteFileWithBase(_ *slog.Logger, _, _ string, _ *winfuse.Stat_t, _ int64) error {
	return nil
}

// ApplyOriginMetadata is a no-op on Android: preserve-metadata is a FUSE
// feature not wired into the mobile API, so there is nothing to apply.
func ApplyOriginMetadata(_ string, _ uint32, _, _ int64) error { return nil }
