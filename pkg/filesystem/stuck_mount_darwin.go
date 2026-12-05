// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package filesystem

import "syscall"

// abortReleasesCallers is false: a forced unmount from this process does not free
// a stuck caller on macFUSE 5.3.3 (measured 2026-12-05). The kernel's
// daemon_timeout does (getMountOptions), so the watchdog only reports here.
const abortReleasesCallers = false

// mntForce is MNT_FORCE in <sys/mount.h>.
const mntForce = 0x80000

// abortKernelSide force-unmounts mp: macFUSE and FSKit then fail every pending
// call on it at once.
func abortKernelSide(mp string) error {
	if mp == "" {
		return nil
	}
	return syscall.Unmount(mp, mntForce)
}
