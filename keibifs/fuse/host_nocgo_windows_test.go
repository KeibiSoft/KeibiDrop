//go:build !cgo && windows

// SPDX-License-Identifier: MIT

package fuse

import (
	"os"
	"os/exec"
	"syscall"
	"testing"
)

// getcontextCase names the case that a child process runs. It is empty in the
// parent.
const getcontextCase = "KEIBIFS_GETCONTEXT_CASE"

// Getcontext outside a file system operation, in a process that did not load
// WinFsp yet: a test that calls a file system method without a mount does
// this. It must answer 0, 0, 0 and not panic, with WinFsp installed and on a
// machine without WinFsp (a CI runner, a person who uses no mount). Each case
// runs in a new process, because a process loads WinFsp only once.
func TestGetcontext_OutsideAnOperation(t *testing.T) {
	switch os.Getenv(getcontextCase) {
	case "":
	case "no-winfsp":
		fsploadFn = func() (*syscall.DLL, error) { return nil, syscall.ERROR_MOD_NOT_FOUND }
		fallthrough
	default:
		if uid, gid, pid := Getcontext(); uid != 0 || gid != 0 || pid != 0 {
			t.Fatalf("Getcontext = %d, %d, %d; want 0, 0, 0", uid, gid, pid)
		}
		return
	}
	for _, c := range []string{"no-winfsp", "winfsp-if-installed"} {
		t.Run(c, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestGetcontext_OutsideAnOperation$", "-test.count=1")
			cmd.Env = append(os.Environ(), getcontextCase+"="+c)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("Getcontext in a new process: %v\n%s", err, out)
			}
		})
	}
}
