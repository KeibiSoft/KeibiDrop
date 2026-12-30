// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build darwin && !ios && cgo

package nwquic

import (
	"errors"
	"io"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
)

// A new read deadline ends every read that waits, not only the first.
func TestRead_ANewDeadlineEndsEveryBlockedRead(t *testing.T) {
	c1, _, stop, err := pipeNWClient(newQServer(t, false))()
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	const readers = 4
	ended := make(chan error, readers)
	for i := 0; i < readers; i++ {
		go func() { _, err := c1.Read(make([]byte, 8)); ended <- err }()
	}
	stacks := make([]byte, 1<<20)
	testkit.Eventually(t, 5*time.Second, time.Millisecond, func() bool {
		return strings.Count(string(stacks[:runtime.Stack(stacks, true)]), "_Cfunc_nwq_read(") == readers
	}, "every read to wait in C")
	if err := c1.SetReadDeadline(time.Now().Add(20 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < readers; i++ {
		select {
		case err := <-ended:
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("a waiting read ended with %v, want the deadline", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%d of %d waiting reads ended at the new deadline, the others still wait", i, readers)
		}
	}
}

// A deadline that has passed ends a read also when bytes are there, and the
// bytes stay for the next one.
func TestRead_APastDeadlineLeavesTheWaitingBytes(t *testing.T) {
	c1, c2, stop, err := pipeNWClient(newQServer(t, false))()
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if _, err := c2.Write([]byte("one message")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len("one message"))
	if _, err := io.ReadFull(c1, got[:1]); err != nil { // the rest has arrived with it
		t.Fatal(err)
	}
	_ = c1.SetReadDeadline(time.Now().Add(-time.Second))
	if n, err := c1.Read(got[1:]); n != 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("a read past its deadline gave %d bytes and %v", n, err)
	}
	_ = c1.SetReadDeadline(time.Time{})
	if _, err := io.ReadFull(c1, got[1:]); err != nil || string(got) != "one message" {
		t.Fatalf("got %q and %v", got, err)
	}
}
