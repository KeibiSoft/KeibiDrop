// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build linux && !android

package filesystem

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

// abortReleasesCallers is true: aborting the FUSE connection fails every pending
// call at once. Not yet run on a Linux machine (experiments/2026-12-05-fuse-never-hang).
const abortReleasesCallers = true

// fuseConnections is the fusectl file system: one folder per FUSE connection,
// named by the minor number of the mount's device.
var fuseConnections = "/sys/fs/fuse/connections"

// abortKernelSide aborts the FUSE connection behind mp: every pending call then
// fails at once, which a lazy unmount alone does not do. The kernel gives the
// abort file to the user who mounted. Then the mount is detached.
func abortKernelSide(mp string) error {
	if mp == "" {
		return nil
	}
	var st syscall.Stat_t
	err := syscall.Stat(mp, &st)
	if err == nil {
		minor := (st.Dev & 0xff) | ((st.Dev >> 12) & 0xfff00)
		err = os.WriteFile(fmt.Sprintf("%s/%d/abort", fuseConnections, minor), []byte("1"), 0)
	}
	_ = exec.Command("fusermount", "-u", "-z", mp).Run() // #nosec G204 -- our own mount point
	return err
}
