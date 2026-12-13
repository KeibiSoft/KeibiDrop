//go:build darwin && cgo

/*
 * stale.go
 *
 * Copyright 2026 KeibiSoft S.R.L.
 * SPDX-License-Identifier: AGPL-3.0-only
 */

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
)

// runStale: a friend's new folder lands behind the volume and is looked up, or
// held open, before its push arrives, then a file inside it. Does a listing of
// the current folder fail with ESTALE?
func runStale(host *fuse.FileSystemHost, src, mnt string) {
	must(os.MkdirAll(filepath.Join(src, "p"), 0o755))
	os.Stat(filepath.Join(mnt, "p")) // the parent is known
	for _, held := range []bool{false, true} {
		name := fmt.Sprintf("A-held-%v", held)
		rel := "/p/" + name
		dir := filepath.Join(mnt, "p", name)
		must(os.Mkdir(filepath.Join(src, "p", name), 0o755)) // the friend's ADD_DIR, on disk
		_, err := os.ReadDir(dir)
		fmt.Printf("== %s: listed before the push: %v\n", name, errnoText(err))
		var f *os.File
		if held {
			f, err = os.Open(dir)
			must(err)
			_, err = f.Readdirnames(-1)
			fmt.Printf("  held open, read: %v\n", errnoText(err))
		}
		ok := host.Notify(rel, fuse.NOTIFY_MKDIR) // the push for the new folder
		_, lerr := os.ReadDir(dir)
		_, serr := os.Stat(dir)
		fmt.Printf("  Notify(MKDIR) %v; list: %v; stat: %v\n", ok, errnoText(lerr), errnoText(serr))
		must(os.WriteFile(filepath.Join(src, "p", name, "probe.bin"), []byte("x"), 0o644)) // a friend's file inside
		ok = host.Notify(rel+"/probe.bin", fuse.NOTIFY_CREATE)
		_, lerr = os.ReadDir(dir)
		fmt.Printf("  Notify(CREATE inside) %v; list: %v\n", ok, errnoText(lerr))
		if f != nil {
			_, err = f.Seek(0, 0)
			_, rerr := f.Readdirnames(-1)
			fmt.Printf("  the held handle, read again: seek %v, read %v\n", errnoText(err), errnoText(rerr))
			f.Close()
		}
		time.Sleep(time.Second)
		ents, lerr := os.ReadDir(dir)
		fmt.Printf("  after 1 s: list %v (%d entries)\n", errnoText(lerr), len(ents))
	}
}

// runStaleRace: a friend's new folder q and q/A land, q/A is listed and held,
// then a local mkdir of q/B races the push for both folders. It reports each
// q/A that stops listing.
func runStaleRace(host *fuse.FileSystemHost, src, mnt string, rounds int) {
	bad := 0
	for i := 0; i < rounds; i++ {
		q := fmt.Sprintf("q%02d", i)
		must(os.MkdirAll(filepath.Join(src, q, "A"), 0o755)) // the friend's two ADD_DIRs, on disk
		a := filepath.Join(mnt, q, "A")
		os.ReadDir(a) // the echo's poll finds it
		f, err := os.Open(a)
		if err == nil {
			f.Readdirnames(-1)
		}
		done := make(chan error, 1)
		go func() { done <- os.Mkdir(filepath.Join(mnt, q, "B"), 0o755) }() // the local mkdir
		host.NotifyItem("/"+q, fuse.NOTIFY_MKDIR)
		host.NotifyItem("/"+q+"/A", fuse.NOTIFY_MKDIR)
		host.PurgeDirs([]string{"/", "/" + q})
		merr := <-done
		_, lerr := os.ReadDir(a)
		var herr error
		if f != nil {
			f.Seek(0, 0)
			_, herr = f.Readdirnames(-1)
			f.Close()
		}
		if lerr != nil || herr != nil || merr != nil {
			bad++
			fmt.Printf("round %d: list %v, held %v, local mkdir %v\n", i, errnoText(lerr), errnoText(herr), errnoText(merr))
		}
	}
	fmt.Printf("stale race: %d of %d rounds broke q/A\n", bad, rounds)
}

// runStalePoll lists a folder every millisecond while friend files land in it,
// each with its push. It reports the first listing error and the failures.
func runStalePoll(host *fuse.FileSystemHost, src, mnt string, files int) {
	must(os.MkdirAll(filepath.Join(src, "poll", "A"), 0o755))
	host.Notify("/poll", fuse.NOTIFY_MKDIR)
	host.Notify("/poll/A", fuse.NOTIFY_MKDIR)
	dir := filepath.Join(mnt, "poll", "A")
	stop := make(chan struct{})
	result := make(chan [2]interface{}, 1)
	go func() {
		var first error
		failed, lists := 0, 0
		for {
			select {
			case <-stop:
				result <- [2]interface{}{first, [2]int{failed, lists}}
				return
			default:
			}
			if _, err := os.ReadDir(dir); err != nil {
				failed++
				if first == nil {
					first = err
				}
			}
			lists++
			time.Sleep(time.Millisecond)
		}
	}()
	for i := 0; i < files; i++ {
		name := fmt.Sprintf("probe-%03d", i)
		must(os.WriteFile(filepath.Join(src, "poll", "A", name), []byte("x"), 0o644))
		host.Notify("/poll/A/"+name, fuse.NOTIFY_CREATE)
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	close(stop)
	r := <-result
	counts := r[1].([2]int)
	_, after := os.ReadDir(dir)
	fmt.Printf("poll: %d of %d listings failed (first: %v); after the run: %v\n", counts[0], counts[1], errnoText(asErr(r[0])), errnoText(after))
}

func asErr(v interface{}) error {
	if e, ok := v.(error); ok {
		return e
	}
	return nil
}
