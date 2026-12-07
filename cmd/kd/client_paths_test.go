// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package main

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/stretchr/testify/require"
)

// shortSocketDir is a folder for a test socket. A Unix socket path has a
// limit of about 104 bytes, and the per-user temp folder of macOS is long.
func shortSocketDir(t *testing.T) string {
	t.Helper()
	base := os.TempDir()
	if runtime.GOOS != "windows" {
		base = "/tmp"
	}
	dir, err := os.MkdirTemp(base, "kdc")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// fakeDaemon answers every request on sock with ok and hands the request to
// the test.
func fakeDaemon(t *testing.T, sock string) <-chan Request {
	t.Helper()
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	got := make(chan Request, 1)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			var req Request
			_ = json.NewDecoder(c).Decode(&req)
			got <- req
			_, _ = c.Write([]byte(`{"ok":true,"data":{}}` + "\n"))
			_ = c.Close()
		}
	}()
	return got
}

// The daemon resolves a path against its own working folder, so the client
// sends local paths absolute against the folder kd ran in. Names on the
// friend's side, contacts, notes and addresses go as typed.
func TestClient_SendsLocalPathsAbsolute(t *testing.T) {
	sock := filepath.Join(shortSocketDir(t), "kd.sock")
	t.Setenv("KD_SOCKET", sock)
	got := fakeDaemon(t, sock)

	t.Chdir(t.TempDir())
	cwd, err := os.Getwd()
	require.NoError(t, err)
	here := func(p ...string) string { return filepath.Join(append([]string{cwd}, p...)...) }
	already := here("sub", "a.txt")

	type pathCase struct {
		cmd        string
		args, want []string
	}
	cases := []pathCase{
		{"add", []string{"notes.txt"}, []string{here("notes.txt")}},
		{"add", []string{already}, []string{already}},
		{"add-as", []string{"draft.txt", "final.txt"}, []string{here("draft.txt"), "final.txt"}},
		{"pull", []string{"report.pdf", "out/report.pdf"}, []string{"report.pdf", here("out", "report.pdf")}},
		{"pull", []string{"report.pdf"}, []string{"report.pdf", here("report.pdf")}},
		{"pull", []string{"/photos/a.jpg"}, []string{"/photos/a.jpg", here("photos", "a.jpg")}},
		{"bench-pull", []string{"big.bin", "big.bin"}, []string{"big.bin", here("big.bin")}},
		{"send", []string{"alice", "a.txt", "--note", "for you", "b.txt"},
			[]string{"alice", here("a.txt"), "--note", "for you", here("b.txt")}},
		{"send", []string{"--note=hi", "alice", "a.txt"}, []string{"--note=hi", "alice", here("a.txt")}},
		{"export-logs", nil, []string{here(sanitizedLogName)}},
		{"sanitize-logs", []string{"logs/out.log"}, []string{here("logs", "out.log")}},
		{"register", []string{"some-code"}, []string{"some-code"}},
		{"connect-lan", []string{"Cloudy Sloth", "192.168.0.35:26491"}, []string{"Cloudy Sloth", "192.168.0.35:26491"}},
	}
	testkit.RunTable(t, cases, func(c pathCase) string { return c.cmd },
		func(t *testing.T, c pathCase) error {
			clientExitCode(c.cmd, c.args)
			req := <-got
			require.Equal(t, c.cmd, req.Command)
			require.Equal(t, c.want, req.Args, "kd %s %q", c.cmd, c.args)
			return nil
		})
}
