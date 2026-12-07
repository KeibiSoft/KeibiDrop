// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build linux && !android

package filesystem

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// abortReleasesCallers is true: aborting the FUSE connection fails every pending
// call at once, as root and as the user who mounted (TestStuckCallReleasesTheMount).
const abortReleasesCallers = true

// fuseConnections is the fusectl file system: one folder per FUSE connection,
// named by the device number of the mount.
var fuseConnections = "/sys/fs/fuse/connections"

// mountInfo lists the mounts that this process sees. The kernel writes it, so a
// read of it makes no call into a FUSE mount.
var mountInfo = "/proc/self/mountinfo"

// abortKernelSide aborts the FUSE connection behind mp: every pending call then
// fails at once, which a lazy unmount alone does not do. The kernel gives the
// abort file to the user who mounted. Then the mount is detached. Nothing here
// calls into the mount: a stat of mp waits on the daemon when the daemon is
// stuck, so the connection number comes from the mount list.
func abortKernelSide(mp string) error {
	if mp == "" {
		return nil
	}
	conn, err := fuseConnection(mp)
	if err == nil {
		err = os.WriteFile(filepath.Join(fuseConnections, strconv.FormatUint(conn, 10), "abort"), []byte("1"), 0)
	}
	_ = exec.Command("fusermount", "-u", "-z", mp).Run() // #nosec G204 -- our own mount point
	return err
}

// fuseConnection returns the number of the FUSE connection that is mounted at mp.
func fuseConnection(mp string) (uint64, error) {
	want := []string{filepath.Clean(mp)}
	// The mount list has the path without symbolic links. Resolve the parent
	// folders only: they are outside the mount.
	if dir, err := filepath.EvalSymlinks(filepath.Dir(want[0])); err == nil {
		if p := filepath.Join(dir, filepath.Base(want[0])); p != want[0] {
			want = append(want, p)
		}
	}
	f, err := os.Open(mountInfo)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	conn, ok, err := fuseConnectionIn(f, want)
	if err == nil && !ok {
		err = fmt.Errorf("no FUSE mount at %s in %s", mp, mountInfo)
	}
	return conn, err
}

// fuseConnectionIn reads a mount list and returns the connection number of the
// last FUSE mount at one of the paths in want: the last one is on top. A line is
// "ID PARENT MAJOR:MINOR ROOT MOUNTPOINT OPTIONS [OPTIONAL...] - TYPE SOURCE SUPER".
// The connection number is the device number as the kernel writes it,
// MAJOR<<20 | MINOR, because fusectl names its folders so.
func fuseConnectionIn(r io.Reader, want []string) (conn uint64, ok bool, err error) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		sep := slices.Index(f, "-")
		if sep < 6 || sep+1 >= len(f) {
			continue
		}
		if t := f[sep+1]; t != "fuse" && !strings.HasPrefix(t, "fuse.") {
			continue
		}
		if !slices.Contains(want, unescapeMountPath(f[4])) {
			continue
		}
		majorText, minorText, found := strings.Cut(f[2], ":")
		major, errMajor := strconv.ParseUint(majorText, 10, 32)
		minor, errMinor := strconv.ParseUint(minorText, 10, 32)
		if !found || errMajor != nil || errMinor != nil {
			continue
		}
		conn, ok = major<<20|minor, true
	}
	return conn, ok, sc.Err()
}

// unescapeMountPath undoes the octal escapes that the kernel writes in a path of
// the mount list, such as \040 for a space.
func unescapeMountPath(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
