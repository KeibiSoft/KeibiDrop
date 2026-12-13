//go:build darwin && cgo

package main

import (
	"crypto/rand"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"

	"github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
)

// resize grows (with random bytes) or shrinks a file to a size, as a second
// process behind the volume.
const resize = `import os,sys
p,n=sys.argv[1],int(sys.argv[2])
s=os.path.getsize(p)
if n>s:
    open(p,'ab').write(os.urandom(n-s))
else:
    os.truncate(p,n)`

// runMatrix measures the stale size under the grant KEIBIFS_GRANT picks (0
// NoCache, 1 ReadCache): an append and a truncate behind the volume, seen via a
// new open and a held fd, the getattr after Notify, and the grant's read cost.
func runMatrix(host *fuse.FileSystemHost, pt *passthrough, src, mnt string) {
	fmt.Printf("matrix: KEIBIFS_GRANT=%q KEIBIFS_INVALIDATE=%q\n", os.Getenv("KEIBIFS_GRANT"), os.Getenv("KEIBIFS_INVALIDATE"))
	for _, c := range []struct {
		name         string
		size0, size1 int
	}{{"G", 64 << 10, 68 << 10}, {"S", 64 << 10, 32 << 10}} {
		p, m := filepath.Join(src, c.name), filepath.Join(mnt, c.name)
		buf := make([]byte, c.size0)
		rand.Read(buf)
		must(os.WriteFile(p, buf, 0o644))
		readLen(m) // warm the caches
		held, err := os.Open(m)
		must(err)
		must(exec.Command("/usr/bin/python3", "-I", "-c", resize, p, strconv.Itoa(c.size1)).Run())
		staleStat := size(m)
		g0 := pt.getattrs.Load()
		rc := host.NotifyErrno("/" + c.name)
		st := size(m)
		g1 := pt.getattrs.Load()
		opened := readLen(m)
		hfi, _ := held.Stat()
		hread := readFd(held)
		held.Close()
		fmt.Printf("%s %d->%d: before notify stat %d; notify errno %d; stat %d (%s), getattr reached the fs %d time(s); new open reads %d (%s); held fd fstat %d, reads %d (%s)\n",
			c.name, c.size0, c.size1, staleStat, rc, st, verdict(st == int64(c.size1)), g1-g0,
			opened, verdict(opened == c.size1), hfi.Size(), hread, verdict(hread == c.size1))
	}

	// The cost of the grant: a 64 MiB sequential read, cold then warm, and
	// stat and read rates over 1000 small files.
	big := filepath.Join(src, "big")
	f, err := os.Create(big)
	must(err)
	chunk := make([]byte, 1<<20)
	for i := 0; i < 64; i++ {
		rand.Read(chunk)
		f.Write(chunk)
	}
	f.Close()
	for _, pass := range []string{"cold", "warm"} {
		t0 := time.Now()
		n := readLen(filepath.Join(mnt, "big"))
		fmt.Printf("seq read %s: %d MiB in %v = %.0f MiB/s\n", pass, n>>20, time.Since(t0).Round(time.Millisecond), float64(n)/(1<<20)/time.Since(t0).Seconds())
	}
	dir := filepath.Join(src, "small")
	must(os.Mkdir(dir, 0o755))
	small := make([]byte, 4096)
	for i := 0; i < 1000; i++ {
		rand.Read(small)
		must(os.WriteFile(filepath.Join(dir, strconv.Itoa(i)), small, 0o644))
	}
	for _, pass := range []string{"stat cold", "stat warm"} {
		t0 := time.Now()
		for i := 0; i < 1000; i++ {
			size(filepath.Join(mnt, "small", strconv.Itoa(i)))
		}
		fmt.Printf("%s: 1000 files in %v = %.0f stat/s\n", pass, time.Since(t0).Round(time.Millisecond), 1000/time.Since(t0).Seconds())
	}
	for _, pass := range []string{"read 4 KiB cold", "read 4 KiB warm"} {
		t0 := time.Now()
		for i := 0; i < 1000; i++ {
			readLen(filepath.Join(mnt, "small", strconv.Itoa(i)))
		}
		fmt.Printf("%s: 1000 files in %v = %.0f files/s\n", pass, time.Since(t0).Round(time.Millisecond), 1000/time.Since(t0).Seconds())
	}
}

// readLen reads a file to EOF through a fresh open and returns the bytes read.
func readLen(path string) int {
	f, err := os.Open(path)
	if err != nil {
		return -1
	}
	defer f.Close()
	n, _ := io.Copy(io.Discard, f)
	return int(n)
}

// readFd reads an open file from offset 0 to EOF and returns the bytes read.
func readFd(f *os.File) int {
	n, _ := io.Copy(io.Discard, io.NewSectionReader(f, 0, 1<<40))
	return int(n)
}
