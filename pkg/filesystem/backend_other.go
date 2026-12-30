// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !darwin && !android

package filesystem

// MacMountBackend: macOS only. Linux and Windows mount through FUSE.
func MacMountBackend() (Backend, Hint) { return BackendFUSE, HintNone }
