// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build darwin && cgo

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
)

// The head-of-line probe (-headofline). In KeibiDrop a read of a friend's file
// waits for the network, and a friend that stops answering holds it for
// seconds. Measured 2026-12-13 through FSKit: a save in another folder waited
// for that read (28.6 s against 7 ms), and the core held only the one Read
// while the save's calls never reached it. Here a Read of a file named slow*
// waits on a gate instead of a friend, so no network and no KeibiDrop are in
// the way: what stalls is keibifs or FSKit.

// gate holds every Read of a slow* file until it is closed, and counts how
// many such Reads are inside the file system at once.
type gate struct {
	open    chan struct{}
	inside  atomic.Int64
	maxSeen atomic.Int64
}

func (g *gate) wait(path string) {
	if g == nil || !strings.HasPrefix(filepath.Base(path), "slow") {
		return
	}
	n := g.inside.Add(1)
	for {
		m := g.maxSeen.Load()
		if n <= m || g.maxSeen.CompareAndSwap(m, n) {
			break
		}
	}
	<-g.open
	g.inside.Add(-1)
}

// The write half of the passthrough: what a save needs (mkdir, create, write,
// fsync, rename) and its clean-up.

func (p *passthrough) Mkdir(path string, mode uint32) int {
	return errno0(syscall.Mkdir(filepath.Join(p.root, path), mode))
}

func (p *passthrough) Create(path string, flags int, mode uint32) (int, uint64) {
	fd, err := syscall.Open(filepath.Join(p.root, path), flags|syscall.O_CREAT, mode)
	if err != nil {
		return errno(err), ^uint64(0)
	}
	return 0, uint64(fd)
}

func (p *passthrough) Write(path string, buff []byte, ofst int64, fh uint64) int {
	n, err := syscall.Pwrite(int(fh), buff, ofst)
	if err != nil {
		return errno(err)
	}
	return n
}

func (p *passthrough) Fsync(path string, datasync bool, fh uint64) int {
	return errno0(syscall.Fsync(int(fh)))
}

func (p *passthrough) Flush(path string, fh uint64) int { return 0 }

func (p *passthrough) Rename(oldpath, newpath string) int {
	return errno0(syscall.Rename(filepath.Join(p.root, oldpath), filepath.Join(p.root, newpath)))
}

func (p *passthrough) Truncate(path string, size int64, fh uint64) int {
	if fh != ^uint64(0) {
		return errno0(syscall.Ftruncate(int(fh), size))
	}
	return errno0(syscall.Truncate(filepath.Join(p.root, path), size))
}

func (p *passthrough) Unlink(path string) int {
	return errno0(syscall.Unlink(filepath.Join(p.root, path)))
}

func (p *passthrough) Rmdir(path string) int {
	return errno0(syscall.Rmdir(filepath.Join(p.root, path)))
}

func (p *passthrough) Chmod(path string, mode uint32) int            { return 0 }
func (p *passthrough) Utimens(path string, tmsp []fuse.Timespec) int { return 0 }

// timedSave is the save a person's editor or kdlink does: mkdir, create,
// write, fsync, close, rename. It returns the time of each step and the total.
func timedSave(dir string) string {
	t0 := time.Now()
	var steps []string
	step := func(name string, fn func() error) error {
		t := time.Now()
		err := fn()
		steps = append(steps, fmt.Sprintf("%s %d", name, time.Since(t).Milliseconds()))
		return err
	}
	tmp := filepath.Join(dir, ".save.tmp")
	var f *os.File
	err := step("mkdir", func() error { return os.MkdirAll(dir, 0o755) })
	if err == nil {
		err = step("create", func() (e error) { f, e = os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600); return })
	}
	if err == nil {
		err = step("write", func() error { _, e := f.Write(make([]byte, 1500)); return e })
	}
	if err == nil {
		err = step("fsync", f.Sync)
	}
	if f != nil {
		if e := step("close", f.Close); err == nil {
			err = e
		}
	}
	if err == nil {
		err = step("rename", func() error { return os.Rename(tmp, filepath.Join(dir, "saved.md")) })
	}
	out := fmt.Sprintf("%d ms (%s)", time.Since(t0).Milliseconds(), strings.Join(steps, ", "))
	if err != nil {
		out += " ERROR " + err.Error()
	}
	return out
}

// holResult is what the head-of-line probe measured.
type holResult struct {
	Baseline   time.Duration // the save before any read is held
	HeldReads  int64         // most Reads of slow* files inside the file system at once
	Save, Stat time.Duration // a save and a stat while the reads are held
	List       time.Duration // a listing of the mount's root while the reads are held
	SaveSteps  string        // the save's steps while held, for the report
	After      time.Duration // the save after the gate opened
	Stuck      int           // of save, stat and list: still waiting when the gate opened
}

// headOfLine holds two reads on the gate, times a save, a stat and a listing
// while they wait (each at most hold), opens the gate, and times the save again.
func headOfLine(pt *passthrough, src, mnt string, hold time.Duration) holResult {
	g := pt.gate
	var r holResult
	for _, n := range []string{"slow1", "slow2"} {
		must(os.WriteFile(filepath.Join(src, n), make([]byte, 4<<20), 0o644))
	}
	t := time.Now()
	timedSave(filepath.Join(mnt, "base"))
	r.Baseline = time.Since(t)
	readDone := make(chan struct{}, 2)
	for _, n := range []string{"slow1", "slow2"} {
		go func(n string) {
			_, _ = os.ReadFile(filepath.Join(mnt, n))
			readDone <- struct{}{}
		}(n)
	}
	for i := 0; i < 50 && g.inside.Load() < 2; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	type done struct {
		what  string
		took  time.Duration
		steps string
	}
	ch := make(chan done, 3)
	go func() {
		t := time.Now()
		steps := timedSave(filepath.Join(mnt, "held"))
		ch <- done{"save", time.Since(t), steps}
	}()
	go func() {
		t := time.Now()
		_, _ = os.Stat(filepath.Join(mnt, "base", "saved.md"))
		ch <- done{"stat", time.Since(t), ""}
	}()
	go func() {
		t := time.Now()
		_, _ = os.ReadDir(mnt)
		ch <- done{"list", time.Since(t), ""}
	}()
	deadline := time.After(hold)
	for pending := 3; pending > 0; {
		select {
		case d := <-ch:
			switch d.what {
			case "save":
				r.Save, r.SaveSteps = d.took, d.steps
			case "stat":
				r.Stat = d.took
			default:
				r.List = d.took
			}
			pending--
		case <-deadline:
			r.Stuck = pending
			r.HeldReads = g.maxSeen.Load()
			close(g.open)
			deadline = nil
		}
	}
	if deadline != nil {
		r.HeldReads = g.maxSeen.Load()
		close(g.open)
	}
	<-readDone
	<-readDone
	t = time.Now()
	timedSave(filepath.Join(mnt, "after"))
	r.After = time.Since(t)
	return r
}

// runHeadOfLine prints the probe's result (-headofline).
func runHeadOfLine(pt *passthrough, src, mnt string, hold time.Duration) {
	r := headOfLine(pt, src, mnt, hold)
	fmt.Printf("baseline save: %d ms\n", r.Baseline.Milliseconds())
	fmt.Printf("held reads inside the file system at once: %d (two readers, two files)\n", r.HeldReads)
	fmt.Printf("while held: save %d ms (%s), stat %d ms, list %d ms; still waiting when the gate opened: %d of 3\n",
		r.Save.Milliseconds(), r.SaveSteps, r.Stat.Milliseconds(), r.List.Milliseconds(), r.Stuck)
	fmt.Printf("save after the gate opened: %d ms\n", r.After.Milliseconds())
}
