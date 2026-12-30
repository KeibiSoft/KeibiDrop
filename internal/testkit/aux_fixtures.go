// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.
//
// ABOUTME: Shared fixtures: loggers, random data, random files, content compare.
// ABOUTME: Replaces the forked helpers spread across the test packages.

package testkit

import (
	"crypto/rand"
	"github.com/stretchr/testify/require"
	"io"
	"log/slog"
	"os"
	"runtime"
	"testing"
)

// Logger returns a text logger that writes to w at the given level.
// It is the general form. Use it when a test must keep its output, for example
// an integration test that logs warnings to stdout for a human to read after a
// failure. Replacing such a logger with DiscardLogger loses that output.
func Logger(w io.Writer, level slog.Level) *slog.Logger {
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: level}))
}

// DiscardLogger drops all output. It replaces the inline
// slog.New(slog.NewTextHandler(io.Discard, nil)) construction.
// slog defaults to LevelInfo when the options are nil, so this is unchanged
// behaviour for those sites.
func DiscardLogger() *slog.Logger {
	return Logger(io.Discard, slog.LevelInfo)
}

// StdoutLogger writes to stdout at the given level.
// The integration tests use this to keep warnings and errors visible.
func StdoutLogger(level slog.Level) *slog.Logger {
	return Logger(os.Stdout, level)
}

// RandBytes returns n cryptographically random bytes.
func RandBytes(t testing.TB, n int) []byte {
	t.Helper()
	buf := make([]byte, n)
	_, err := rand.Read(buf)
	require.NoError(t, err)
	return buf
}

// RequirePerm checks the Unix permission bits of path. Windows has none: Go
// reports 0666 for a file and 0777 for a directory, and the ACL decides access.
func RequirePerm(t testing.TB, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	if runtime.GOOS == "windows" {
		t.Log("Windows: permission bits not checked, the ACL decides access")
		return
	}
	require.Equal(t, want, info.Mode().Perm())
}
