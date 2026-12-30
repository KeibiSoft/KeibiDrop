// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build darwin

package checkfuse

import (
	"log/slog"

	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
)

// macBackend picks FSKit on macOS 27 and later with our module switched on,
// else macFUSE when installed (filesystem.PickMacBackend). It returns whether
// there is a virtual folder, and the hint for the log.
func macBackend() (bool, string) {
	backend, hint := filesystem.MacMountBackend()
	slog.Warn("FUSE darwin check", "backend", string(backend), "hint", string(hint))
	return backend != filesystem.BackendNone, macHintText(hint)
}

// macHintText is the log line for a hint; the app shows its own words.
func macHintText(h filesystem.Hint) string {
	switch h {
	case filesystem.HintEnableModule:
		return "For the virtual folder, switch KeibiDrop on in System Settings > General > Login Items & Extensions > File System Extensions."
	case filesystem.HintInstallMacFUSE:
		return "macFUSE not found. Install it for virtual folder support: https://macfuse.github.io/ or: brew install macfuse"
	case filesystem.HintReinstall:
		return "KeibiDrop's file system extension is missing. Install KeibiDrop again for virtual folder support."
	}
	return ""
}
