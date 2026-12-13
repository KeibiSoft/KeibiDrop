// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build windows

package filesystem

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

// setFileTimes gives path its creation, access and write times, as a copy
// that keeps them does.
func setFileTimes(t *testing.T, path string, created, accessed, written time.Time) {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	require.NoError(t, err)
	h, err := windows.CreateFile(p, windows.FILE_WRITE_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	require.NoError(t, err)
	defer windows.CloseHandle(h)
	c := windows.NsecToFiletime(created.UnixNano())
	a := windows.NsecToFiletime(accessed.UnixNano())
	w := windows.NsecToFiletime(written.UnixNano())
	require.NoError(t, windows.SetFileTime(h, &c, &a, &w))
}

// The Windows stat reports the access and creation times the disk keeps, not
// the write time for all three, so a forensic copy keeps its times.
func TestStatFromFileInfo_KeepsAccessAndCreationTimes(t *testing.T) {
	p := filepath.Join(t.TempDir(), "evidence.txt")
	require.NoError(t, os.WriteFile(p, []byte("x"), 0o644))
	created := time.Date(2020, 1, 2, 3, 4, 5, 600, time.UTC) // NTFS keeps 100 ns ticks
	accessed := time.Date(2021, 2, 3, 4, 5, 6, 700, time.UTC)
	written := time.Date(2022, 3, 4, 5, 6, 7, 800, time.UTC)
	setFileTimes(t, p, created, accessed, written)

	st, err := platLstat(p)
	require.NoError(t, err)
	require.Equal(t, written.UnixNano(), st.Mtim.Sec*1e9+st.Mtim.Nsec)
	require.Equal(t, accessed.UnixNano(), st.Atim.Sec*1e9+st.Atim.Nsec, "the access time, not the write time")
	require.Equal(t, created.UnixNano(), st.Birthtim.Sec*1e9+st.Birthtim.Nsec, "the creation time, not the write time")
	require.Equal(t, written.UnixNano(), st.Ctim.Sec*1e9+st.Ctim.Nsec, "no change time without a handle: the write time")
}
