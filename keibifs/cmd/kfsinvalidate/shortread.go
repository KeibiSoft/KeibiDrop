//go:build darwin && cgo

package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
)

// runShortRead checks what an app gets when a read returns less than the size
// the kernel holds: the file empties behind the volume, with Getattr honest or
// still old. A marker file shows a reused buffer.
func runShortRead(host *fuse.FileSystemHost, pt *passthrough, src, mnt string) {
	const n = 968
	marker := bytes.Repeat([]byte("MARKER-B"), (64<<10)/8)
	must(os.WriteFile(filepath.Join(src, "marker"), marker, 0o644))
	for _, keep := range []bool{false, true} {
		name := "short-honest"
		if keep {
			name = "short-keepsize"
		}
		must(os.WriteFile(filepath.Join(src, name), bytes.Repeat([]byte{'a'}, n), 0o644))
		m := filepath.Join(mnt, name)
		fmt.Printf("== %s: stat through the mount: size %d\n", name, size(m))
		if keep {
			pt.keepSize.Store("/"+name, int64(n))
		}
		must(os.Truncate(filepath.Join(src, name), 0))
		b, err := os.ReadFile(filepath.Join(mnt, "marker"))
		fmt.Printf("  read marker: %d bytes, err %v\n", len(b), err)
		for i, wait := range []time.Duration{0, time.Second} {
			time.Sleep(wait)
			f, err := os.Open(m)
			if err != nil {
				fmt.Printf("  read %d: open: %v\n", i+1, err)
				continue
			}
			buf := make([]byte, 64<<10)
			k, rerr := f.Read(buf)
			f.Close()
			fmt.Printf("  read %d: read(2) gave %d bytes, err %v: %s\n", i+1, k, rerr, classify(buf[:k], marker))
		}
		fmt.Printf("  stat after the reads: size %d\n", size(m))
	}
}

// classify says what bytes an app got from a file the file system emptied:
// none is right; anything else came from somewhere other than the file.
func classify(got, marker []byte) string {
	if len(got) == 0 {
		return "0 bytes (end of file, as FUSE)"
	}
	zero, old := 0, 0
	for _, c := range got {
		switch c {
		case 0:
			zero++
		case 'a':
			old++
		}
	}
	head := got
	if len(head) > 16 {
		head = head[:16]
	}
	return fmt.Sprintf("STALE: %d zero, %d old 'a', %d other, marker inside: %v, first bytes % x",
		zero, old, len(got)-zero-old, bytes.Contains(got, []byte("MARKER-B")), head)
}
