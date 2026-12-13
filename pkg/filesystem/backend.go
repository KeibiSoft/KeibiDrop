// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !android

package filesystem

import winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"

// Backend is what mounts the virtual folder. Linux and Windows always use FUSE
// (libfuse, WinFsp); macOS picks one (PickMacBackend).
type Backend string

const (
	BackendNone  Backend = ""      // no virtual folder: KeibiDrop runs without a mount
	BackendFUSE  Backend = "fuse"  // macFUSE, libfuse or WinFsp
	BackendFSKit Backend = "fskit" // FSKit and the KeibiFS file system module, macOS 27 and later
)

// Hint names what the user can do to get the virtual folder.
type Hint string

const (
	HintNone           Hint = ""
	HintEnableModule   Hint = "enable-module"   // switch KeibiDrop on in System Settings (macOS 27 and later)
	HintInstallMacFUSE Hint = "install-macfuse" // macOS 26 and older
	HintReinstall      Hint = "reinstall"       // this install has no KeibiFS module
)

// The two halves of macFUSE. cgofuse loads the library, and the mount needs
// the file system bundle. A half-removed macFUSE keeps one without the other:
// then every mount fails with "cannot find FUSE", so it must not count.
const (
	MacFUSELib    = `/usr/local/lib/libfuse.2.dylib`
	MacFUSEBundle = `/Library/Filesystems/macfuse.fs`
)

// MacFUSEInstalled reports true only when both halves of macFUSE are installed.
func MacFUSEInstalled(exists func(string) bool) bool {
	return exists(MacFUSELib) && exists(MacFUSEBundle)
}

// PickMacBackend picks the backend on macOS; override is KD_FUSE_BACKEND
// ("fskit" or "fuse"). From macOS 27 FSKit wins and its switch hint comes
// first. On Apple Silicon (appleSilicon) without macFUSE, FSKit is the
// default unless the module is switched off. macFUSE runs only when
// installed, and is never suggested.
func PickMacBackend(osMajor int, appleSilicon bool, module winfuse.ModuleState, macFUSE bool, override string) (Backend, Hint) {
	switch override {
	case string(BackendFSKit):
		return BackendFSKit, HintNone
	case string(BackendFUSE):
		if macFUSE {
			return BackendFUSE, HintNone
		}
		return BackendNone, HintInstallMacFUSE
	}
	if osMajor < 27 {
		if macFUSE {
			return BackendFUSE, HintNone
		}
		return BackendNone, HintInstallMacFUSE
	}
	// Apple Silicon without macFUSE: FSKit is the default unless FSKit reports
	// the module switched off. Absent and Unknown can mean that this binary
	// cannot see the module: FSClient lists it only to a caller signed by our
	// team, and a build from source is ad-hoc signed. The mount then says
	// whether the module is on. With macFUSE installed the rule below holds:
	// a release without the module keeps its folder through macFUSE.
	if appleSilicon && !macFUSE && module != winfuse.ModuleOff {
		return BackendFSKit, HintNone
	}
	hint := HintEnableModule
	switch module {
	case winfuse.ModuleOn:
		return BackendFSKit, HintNone
	case winfuse.ModuleAbsent:
		hint = HintReinstall
	}
	if macFUSE {
		if module == winfuse.ModuleAbsent {
			return BackendFUSE, HintNone
		}
		return BackendFUSE, hint
	}
	return BackendNone, hint
}
