//go:build darwin && cgo

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
)

// runNegative checks whether the kernel keeps a failed lookup after the name
// appears behind the volume, and what drops it, for the root and a subfolder.
func runNegative(host *fuse.FileSystemHost, src, mnt string) {
	must(os.MkdirAll(filepath.Join(src, "sub"), 0o755))
	os.Stat(filepath.Join(mnt, "sub")) // the directory itself is known
	dirs := []string{"", "sub"}
	if os.Getenv("NEG_HOLD_CWD") == "1" {
		// A shell whose working directory is the subdirectory, as when a
		// user has cd'ed into it: is a revoke of the directory deferred, and
		// does the shell keep a working directory?
		must(os.MkdirAll(filepath.Join(src, "held"), 0o755))
		errPath := filepath.Join(os.TempDir(), fmt.Sprintf("kfs-held-shell-%d.err", os.Getpid()))
		sh := exec.Command("/bin/sh", "-c", "cd \"$1\" && while :; do ls . > /dev/null 2>> \"$2\" || echo ls-failed >> \"$2\"; sleep 0.5; done",
			"sh", filepath.Join(mnt, "held"), errPath)
		must(sh.Start())
		defer func() {
			sh.Process.Kill()
			sh.Wait()
			b, _ := os.ReadFile(errPath)
			os.Remove(errPath)
			fmt.Printf("the shell in /held: errors while it ran: %q\n", string(b))
		}()
		time.Sleep(time.Second)
		dirs = []string{"held"}
	}
	for _, dir := range dirs {
		name := filepath.Join(dir, "late")
		m := filepath.Join(mnt, name)
		_, err := os.Stat(m)
		fmt.Printf("== %s: first stat of the missing name: %v\n", "/"+dir, errnoText(err))
		must(os.WriteFile(filepath.Join(src, name), []byte("hi"), 0o644))
		_, err = os.Stat(m)
		fmt.Printf("  created behind the volume, stat again: %v\n", errnoText(err))
		parent := "/" + dir
		rc := host.NotifyErrno(parent)
		os.Stat(filepath.Dir(m)) // refetch the parent's attributes (its mtime changed)
		_, err = os.Stat(m)
		fmt.Printf("  Notify(%q) errno %d, stat of the parent, stat again: %v\n", parent, rc, errnoText(err))
		start := time.Now()
		for time.Since(start) < 10*time.Second {
			if _, err = os.Stat(m); err == nil {
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
		fmt.Printf("  after up to 10 s of stats: %v (%v)\n", errnoText(err), time.Since(start).Round(100*time.Millisecond))
		ents, _ := os.ReadDir(filepath.Dir(m))
		listed := false
		for _, e := range ents {
			listed = listed || e.Name() == "late"
		}
		fmt.Printf("  readdir lists it: %v\n", listed)
	}
}

func errnoText(err error) string {
	if err == nil {
		return "FOUND"
	}
	if pe, ok := err.(*os.PathError); ok {
		if e, ok := pe.Err.(syscall.Errno); ok {
			return "errno " + e.Error()
		}
	}
	return err.Error()
}
