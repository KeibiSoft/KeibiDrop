// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build cgo || windows

package checkfuse

// buildCanMount: this build drives FUSE (cgo on Linux and macOS; WinFsp's DLL
// on Windows, with or without cgo).
const buildCanMount = true
