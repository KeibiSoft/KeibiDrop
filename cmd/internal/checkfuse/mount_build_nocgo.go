// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !cgo && !windows

package checkfuse

// buildCanMount: a Linux or macOS build without cgo has a host that never
// mounts, so FUSE counts as absent and the binary runs without a mount.
const buildCanMount = false
