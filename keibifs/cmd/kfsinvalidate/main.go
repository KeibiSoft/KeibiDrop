//go:build darwin && cgo

// Command kfsinvalidate checks macOS 27 kernel cache invalidation through the
// FSKit bridge: files change behind a read-only passthrough mount and are read
// before and after Notify. KEIBIFS_INVALIDATE="action,type,mode" sets the call.
//
//	go run ./cmd/kfsinvalidate [-mnt /tmp/kfsinval-mnt] [-n 50]
package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
)

// passthrough serves a folder read-only: enough for the proof, whose changes
// happen behind the volume.
type passthrough struct {
	fuse.FileSystemBase
	root     string
	getattrs atomic.Int64 // Getattr calls that reached the file system
	keepSize sync.Map     // path -> size Getattr keeps reporting after the file shrank behind the volume
	gate     *gate        // -headofline: holds the Reads of slow* files; nil otherwise
}

func errno(err error) int {
	if e, ok := err.(syscall.Errno); ok {
		return -int(e)
	}
	return -fuse.EIO
}

func fill(st *fuse.Stat_t, s *syscall.Stat_t) {
	ts := func(t syscall.Timespec) fuse.Timespec { return fuse.Timespec{Sec: t.Sec, Nsec: t.Nsec} }
	*st = fuse.Stat_t{Dev: uint64(s.Dev), Ino: s.Ino, Mode: uint32(s.Mode), Nlink: uint32(s.Nlink),
		Uid: s.Uid, Gid: s.Gid, Rdev: uint64(s.Rdev), Size: s.Size, Atim: ts(s.Atimespec),
		Mtim: ts(s.Mtimespec), Ctim: ts(s.Ctimespec), Blksize: int64(s.Blksize), Blocks: s.Blocks,
		Birthtim: ts(s.Birthtimespec), Flags: s.Flags}
}

func (p *passthrough) Getattr(path string, st *fuse.Stat_t, fh uint64) int {
	p.getattrs.Add(1)
	var s syscall.Stat_t
	if err := syscall.Lstat(filepath.Join(p.root, path), &s); err != nil {
		return errno(err)
	}
	fill(st, &s)
	if v, ok := p.keepSize.Load(path); ok {
		st.Size = v.(int64)
	}
	return 0
}

func (p *passthrough) Open(path string, flags int) (int, uint64) {
	// The access mode the caller asked for: the proofs read, -headofline writes.
	fd, err := syscall.Open(filepath.Join(p.root, path), flags&(syscall.O_ACCMODE|syscall.O_APPEND|syscall.O_TRUNC), 0)
	if err != nil {
		return errno(err), ^uint64(0)
	}
	return 0, uint64(fd)
}

func (p *passthrough) Read(path string, buff []byte, ofst int64, fh uint64) int {
	p.gate.wait(path)
	n, err := syscall.Pread(int(fh), buff, ofst)
	if err != nil {
		return errno(err)
	}
	return n
}

func (p *passthrough) Release(path string, fh uint64) int { return errno0(syscall.Close(int(fh))) }

func (p *passthrough) Readdir(path string, fill func(string, *fuse.Stat_t, int64) bool, ofst int64, fh uint64) int {
	ents, err := os.ReadDir(filepath.Join(p.root, path))
	if err != nil {
		return errno(err)
	}
	fill(".", nil, 0)
	fill("..", nil, 0)
	for _, e := range ents {
		if !fill(e.Name(), nil, 0) {
			break
		}
	}
	return 0
}

func errno0(err error) int {
	if err == nil {
		return 0
	}
	return errno(err)
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "kfsinvalidate:", err)
		os.Exit(1)
	}
}

func sum(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return "error: " + err.Error()
	}
	h := sha256.Sum256(b)
	return fmt.Sprintf("%x", h[:6])
}

func size(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return -1
	}
	return fi.Size()
}

func names(dir string) string {
	ents, _ := os.ReadDir(dir)
	var n []string
	for _, e := range ents {
		n = append(n, e.Name())
	}
	return strings.Join(n, ",")
}

func cpu() time.Duration {
	var ru syscall.Rusage
	syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

func mounted(mnt string) bool {
	out, _ := exec.Command("mount").Output()
	return bytes.Contains(out, []byte(" on /private"+mnt+" ")) || bytes.Contains(out, []byte(" on "+mnt+" "))
}

func main() {
	mnt := flag.String("mnt", "/tmp/kfsinval-mnt", "mount point")
	n := flag.Int("n", 50, "Notify calls to time")
	matrix := flag.Bool("matrix", false, "run the size matrix and the cost runs instead of the proof")
	coherency := flag.Bool("coherency", false, "run the closed-file coherency test instead of the proof")
	negative := flag.Bool("negative", false, "run the failed-lookup test instead of the proof")
	stale := flag.Bool("estale", false, "run the stale-folder test (a push racing a lookup) instead of the proof")
	headofline := flag.Bool("headofline", false, "run the head-of-line probe: do reads held on a gate stall a save elsewhere?")
	hold := flag.Duration("hold", 10*time.Second, "-headofline: how long the gate stays shut")
	short := flag.Bool("shortread", false, "run the short-read test (a read below the size the kernel holds) instead of the proof")
	flag.Parse()
	fmt.Printf("macOS %s, KEIBIFS_INVALIDATE=%q\n", strings.TrimSpace(run("sw_vers", "-productVersion")), os.Getenv("KEIBIFS_INVALIDATE"))

	src, err := os.MkdirTemp("", "kfsinval-src")
	must(err)
	defer os.RemoveAll(src)
	must(os.MkdirAll(*mnt, 0o755))
	a, b := make([]byte, 1<<20), make([]byte, 64<<10)
	rand.Read(a)
	rand.Read(b)
	must(os.WriteFile(filepath.Join(src, "A"), a, 0o644))
	must(os.WriteFile(filepath.Join(src, "B"), b, 0o644))

	pt := &passthrough{root: src}
	if *headofline {
		pt.gate = &gate{open: make(chan struct{})}
	}
	host := fuse.NewFileSystemHost(pt)
	done := make(chan bool, 1)
	go func() { done <- host.Mount(*mnt, []string{"-o", "backend=fskit"}) }() // an FSKit-only proof
	for i := 0; i < 100 && !mounted(*mnt); i++ {
		time.Sleep(100 * time.Millisecond)
	}
	if !mounted(*mnt) {
		must(fmt.Errorf("%s did not mount", *mnt))
	}
	mA, mB := filepath.Join(*mnt, "A"), filepath.Join(*mnt, "B")
	if *matrix || *coherency || *negative || *stale || *short || *headofline {
		switch {
		case *headofline:
			runHeadOfLine(pt, src, *mnt, *hold)
		case *short:
			runShortRead(host, pt, src, *mnt)
		case *stale:
			if os.Getenv("STALE_POLL") != "" {
				runStalePoll(host, src, *mnt, 200)
			} else {
				runStale(host, src, *mnt)
				runStaleRace(host, src, *mnt, 40)
			}
		case *matrix:
			runMatrix(host, pt, src, *mnt)
		case *coherency:
			runCoherency(host, pt, src, *mnt)
		default:
			runNegative(host, src, *mnt)
		}
		host.Unmount()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			fmt.Println("unmount: no return within 5 s")
		}
		return
	}

	fmt.Printf("warm:    A %s (src %s), B size %d (src %d)\n", sum(mA), sum(filepath.Join(src, "A")), size(mB), size(filepath.Join(src, "B")))
	sum(mB)

	// An app that holds B open across the change and the Notify.
	held, err := os.Open(mB)
	must(err)

	// A second process changes A at the same size and B's size, behind the
	// volume.
	must(exec.Command("/bin/sh", "-c", fmt.Sprintf(
		"dd if=/dev/urandom of=%q bs=65536 count=1 seek=3 conv=notrunc 2>/dev/null && head -c 4096 /dev/urandom >> %q",
		filepath.Join(src, "A"), filepath.Join(src, "B"))).Run())
	newA, newB := sum(filepath.Join(src, "A")), size(filepath.Join(src, "B"))
	report := func(when string) {
		gotA, gotB := sum(mA), size(mB)
		fmt.Printf("%-8s A %s (want %s, %s), B size %d (want %d, %s)\n", when+":", gotA, newA, verdict(gotA == newA),
			gotB, newB, verdict(gotB == newB))
	}
	report("before")

	t0 := time.Now()
	rcA := host.NotifyErrno("/A")
	dA := time.Since(t0)
	t0 = time.Now()
	rcB := host.NotifyErrno("/B")
	dB := time.Since(t0)
	fmt.Printf("notify:  A errno %d in %v, B errno %d in %v\n", rcA, dA, rcB, dB)
	report("after")
	hb := make([]byte, 8192)
	hn, herr := held.ReadAt(hb, 65536-4096)
	fmt.Printf("held fd: read %d bytes at 61440, err %v\n", hn, herr)
	// Does the stale size expire on its own, and what does a read to EOF
	// return?
	start := time.Now()
	for _, d := range []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second} {
		time.Sleep(time.Until(start.Add(d)))
		fmt.Printf("after +%v: B size %d\n", d, size(mB))
	}
	if all, err := os.ReadFile(mB); err == nil {
		fmt.Printf("read to EOF: B gives %d bytes (want %d)\n", len(all), newB)
	}

	// Root: a new name behind the volume, then root invalidation.
	names(*mnt)
	must(os.WriteFile(filepath.Join(src, "C"), []byte("new"), 0o644))
	fmt.Printf("root before: [%s]\n", names(*mnt))
	t0 = time.Now()
	rcR := host.NotifyErrno("/")
	fmt.Printf("root notify: errno %d in %v; after: [%s]\n", rcR, time.Since(t0), names(*mnt))

	// A subdirectory: does invalidating the parent refresh a child's size,
	// where invalidating the child itself does not?
	must(os.Mkdir(filepath.Join(src, "D"), 0o755))
	e := make([]byte, 64<<10)
	rand.Read(e)
	must(os.WriteFile(filepath.Join(src, "D", "E"), e, 0o644))
	mE := filepath.Join(*mnt, "D", "E")
	sum(mE)
	size(mE)
	must(exec.Command("/bin/sh", "-c", fmt.Sprintf("head -c 4096 /dev/urandom >> %q", filepath.Join(src, "D", "E"))).Run())
	wantE := size(filepath.Join(src, "D", "E"))
	gotE := size(mE)
	fmt.Printf("sub before:        E size %d (want %d, %s)\n", gotE, wantE, verdict(gotE == wantE))
	rcE := host.NotifyErrno("/D/E")
	gotE = size(mE)
	fmt.Printf("sub item notify:   errno %d; E size %d (%s)\n", rcE, gotE, verdict(gotE == wantE))
	rcD := host.NotifyErrno("/D")
	gotE = size(mE)
	fmt.Printf("sub parent notify: errno %d; E size %d (%s)\n", rcD, gotE, verdict(gotE == wantE))

	// Latency and CPU per call, on a warm A.
	sum(mA)
	lat := make([]time.Duration, 0, *n)
	c0 := cpu()
	for i := 0; i < *n; i++ {
		t0 = time.Now()
		if rc := host.NotifyErrno("/A"); rc != 0 {
			fmt.Printf("call %d: errno %d\n", i, rc)
		}
		lat = append(lat, time.Since(t0))
	}
	c1 := cpu()
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	if len(lat) > 0 {
		fmt.Printf("latency over %d calls: p50 %v, p90 %v, max %v; this process's CPU %v per call\n",
			len(lat), lat[len(lat)/2], lat[len(lat)*9/10], lat[len(lat)-1], (c1-c0)/time.Duration(len(lat)))
	}

	// Close the held file before the unmount: umount reports the volume busy
	// while a process holds a file on it.
	held.Close()
	host.Unmount()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		fmt.Println("unmount: no return within 5 s")
	}
}

func verdict(fresh bool) string {
	if fresh {
		return "FRESH"
	}
	return "STALE"
}

func run(name string, args ...string) string {
	out, _ := exec.Command(name, args...).Output()
	return string(out)
}
