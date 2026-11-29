//go:build windows

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package filesystem

import (
	"errors"
	"io/fs"
	"syscall"
	"time"
)

const (
	// sidecarReplaceRetries bounds the wait for a replace in progress, about 1
	// ms each.
	sidecarReplaceRetries = 50
	// sidecarTempMaxAge: a writer renames its temp within milliseconds; an
	// older temp is a crash leftover and means no write in progress.
	sidecarTempMaxAge = 2 * time.Second
)

// readSidecarFile reads a sidecar. On NTFS a writeFileAtomic replace hides the
// name for an instant, so a miss is retried once, then while the writer's temp
// file exists.
func readSidecarFile(path string) ([]byte, error) {
	data, err := readShared(path)
	for i := 0; i < sidecarReplaceRetries && errors.Is(err, fs.ErrNotExist); i++ {
		if data, err = readShared(path); !errors.Is(err, fs.ErrNotExist) || !sidecarWriteInFlight(path) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	return data, err
}

// sidecarWriteInFlight reports a recent writeFileAtomic temp file next to path.
func sidecarWriteInFlight(path string) bool {
	p, err := syscall.UTF16PtrFromString(path + ".*.tmp")
	if err != nil {
		return false
	}
	var fd syscall.Win32finddata
	h, err := syscall.FindFirstFile(p, &fd)
	if err != nil {
		return false
	}
	defer func() { _ = syscall.FindClose(h) }()
	for {
		if time.Since(time.Unix(0, fd.LastWriteTime.Nanoseconds())) < sidecarTempMaxAge {
			return true
		}
		if syscall.FindNextFile(h, &fd) != nil {
			return false
		}
	}
}
