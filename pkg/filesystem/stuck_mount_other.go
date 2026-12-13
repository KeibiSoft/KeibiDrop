// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !darwin && !linux && !android

package filesystem

// abortReleasesCallers is false: WinFsp completes a stuck call only when the
// handler returns (measured 2026-12-05), so an unmount from here frees no caller.
// The fix is the host answering by the deadline; until then the watchdog reports.
const abortReleasesCallers = false

// abortKernelSide has nothing to do here: on Windows host.Unmount stops the
// WinFsp volume, which completes every pending request.
func abortKernelSide(string) error { return nil }
