// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
//
// ABOUTME: Test-side helpers for the engine's seams and logs: swap a seam for
// ABOUTME: one test, and a logger whose lines go to t.Log.

package testkit

import (
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/internal/seam"
)

// Swap stores v in s for the rest of the test. The old value comes back in a
// cleanup, after the cleanups registered later, such as an engine's shutdown.
func Swap[T any](t testing.TB, s *seam.Value[T], v T) {
	t.Helper()
	old := s.Load()
	s.Store(v)
	t.Cleanup(func() { s.Store(old) })
}

// TestLogger is the logger for an engine that a test builds. Its lines go to
// t.Log at Info and above, so go test prints them only for a failed test or
// with -v. KD_TEST_LOG=1 writes every level to stderr instead.
func TestLogger(t testing.TB) *slog.Logger {
	if os.Getenv("KD_TEST_LOG") == "1" {
		return Logger(os.Stderr, slog.LevelDebug)
	}
	w := &tbWriter{t: t}
	t.Cleanup(w.stop)
	return Logger(w, slog.LevelInfo)
}

// tbWriter gives each line to t.Log until the test's cleanups run. An engine
// goroutine can log after the test ends, and t.Log then panics.
type tbWriter struct {
	mu   sync.Mutex
	t    testing.TB
	done bool
}

func (w *tbWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.done {
		w.t.Log(strings.TrimSuffix(string(p), "\n"))
	}
	return len(p), nil
}

func (w *tbWriter) stop() {
	w.mu.Lock()
	w.done = true
	w.mu.Unlock()
}
