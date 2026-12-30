//go:build darwin && cgo

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
)

// runCoherency is the closed-file test: behind the volume A changes at the same
// size and B grows. It reports what stat and read see before and after Notify,
// and whether a getattr reached the file system.
func runCoherency(host *fuse.FileSystemHost, pt *passthrough, src, mnt string) {
	sA, mA := filepath.Join(src, "A"), filepath.Join(mnt, "A")
	sB, mB := filepath.Join(src, "B"), filepath.Join(mnt, "B")
	sum(mA)
	sum(mB)
	os.Stat(mA)
	os.Stat(mB)

	old, err := os.Stat(sA)
	must(err)
	newTime := old.ModTime().Add(10*time.Second + 123456789)
	must(exec.Command("/bin/sh", "-c", fmt.Sprintf(
		"dd if=/dev/urandom of=%q bs=65536 count=1 seek=3 conv=notrunc 2>/dev/null && head -c 4096 /dev/urandom >> %q",
		sA, sB)).Run())
	must(os.Chtimes(sA, newTime, newTime))
	wantA, wantB := sum(sA), size(sB)
	stB, err := os.Stat(sB)
	must(err)
	wantBTime := stB.ModTime()

	report := func(when string) {
		fa, errA := os.Stat(mA)
		fb, errB := os.Stat(mB)
		if errA != nil || errB != nil {
			fmt.Printf("%-13s stat failed: %v %v\n", when+":", errA, errB)
			return
		}
		gotA := sum(mA)
		fmt.Printf("%-13s A bytes %s, A mtime %s; B size %s, B mtime %s\n", when+":",
			verdict(gotA == wantA), verdict(fa.ModTime().Equal(newTime)),
			verdict(fb.Size() == wantB), verdict(fb.ModTime().Equal(wantBTime)))
	}
	report("before")
	g0 := pt.getattrs.Load()
	rcA, rcB := host.NotifyErrno("/A"), host.NotifyErrno("/B")
	fmt.Printf("notify:       A errno %d, B errno %d\n", rcA, rcB)
	report("after")
	fmt.Printf("getattr calls that reached the file system after the Notify: %d\n", pt.getattrs.Load()-g0)
	time.Sleep(time.Second)
	report("after +1 s")
}
