// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: A daemon whose saved identity cannot be read stops with a clear
// ABOUTME: message; it never goes on under a new code with no contacts.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const runDaemonEnv = "KD_TEST_RUN_DAEMON"

// TestRunDaemonProcess is the daemon that startDaemon runs, not a test.
func TestRunDaemonProcess(t *testing.T) {
	if os.Getenv(runDaemonEnv) != "1" {
		t.Skip("runs only as the process of another test")
	}
	runDaemon()
}

// daemonCommand is the daemon as its own process, on dir and nothing else.
func daemonCommand(ctx context.Context, dir string, extra ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRunDaemonProcess$") //nolint:gosec // this test binary
	cmd.Env = append(os.Environ(), append([]string{
		runDaemonEnv + "=1",
		"KEIBIDROP_CONFIG_DIR=" + dir,
		"KD_SAVE_PATH=" + filepath.Join(dir, "save"),
		"KD_LOG_FILE=" + filepath.Join(dir, "log"),
		"KD_SOCKET=" + filepath.Join(dir, "s"),
		"KD_NO_FUSE=1",
		"KD_RELAY=http://127.0.0.1:9",
		"KD_BRIDGE=127.0.0.1:9",
		"KD_INBOUND_PORT=26937",
		"KD_OUTBOUND_PORT=26938",
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent",
	}, extra...)...)
	return cmd
}

// startDaemon runs the daemon as its own process on dir, until it exits or
// says that it is up, and returns what it printed and whether it exited by
// itself with an error.
func startDaemon(t *testing.T, dir string, extra ...string) (stdout, stderr string, failed bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := daemonCommand(ctx, dir, extra...)
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	out, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	up := false
	var outBuf bytes.Buffer
	buf := make([]byte, 64<<10)
	for {
		n, rerr := out.Read(buf)
		outBuf.Write(buf[:n])
		if strings.Contains(outBuf.String(), `"fingerprint"`) {
			up = true
			_ = cmd.Process.Kill()
			break
		}
		if rerr != nil {
			break
		}
	}
	werr := cmd.Wait()
	return outBuf.String(), errBuf.String(), !up && werr != nil
}

func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "kd") // a socket path has to stay short
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestDaemon_UnreadableIdentityStopsTheStart(t *testing.T) {
	dir := shortDir(t)
	file := filepath.Join(dir, "identity.enc")
	damaged := []byte("not an identity")
	require.NoError(t, os.WriteFile(file, damaged, 0o600))

	stdout, stderr, failed := startDaemon(t, dir)
	require.NotContains(t, stdout, `"fingerprint"`, "it came up under a temporary code")
	require.True(t, failed, "it must exit with an error")

	var line string
	for l := range strings.Lines(stderr) {
		if strings.HasPrefix(l, "{") {
			line = l
		}
	}
	var resp Response
	require.NoError(t, json.Unmarshal([]byte(line), &resp), "stderr: %s", stderr)
	require.False(t, resp.OK)
	require.Contains(t, resp.Error, file, "the message names the file")
	require.Contains(t, resp.Error, "KD_INCOGNITO=1")

	kept, err := os.ReadFile(file) //nolint:gosec // a test's own file
	require.NoError(t, err)
	require.Equal(t, damaged, kept, "the file is left as it was")
}

func TestDaemon_UnreadableContactsStopTheStart(t *testing.T) {
	dir := shortDir(t)
	_, stderr, failed := startDaemon(t, dir)
	require.False(t, failed, "precondition: the first start makes an identity: %s", stderr)
	require.FileExists(t, filepath.Join(dir, "identity.enc"))
	file := filepath.Join(dir, "contacts.enc")
	require.NoError(t, os.WriteFile(file, []byte("not contacts"), 0o600))

	stdout, stderr, failed := startDaemon(t, dir)
	require.NotContains(t, stdout, `"fingerprint"`)
	require.True(t, failed)
	require.Contains(t, stderr, "contacts.enc")
}

func TestDaemon_IncognitoStartsPastAnUnreadableIdentity(t *testing.T) {
	dir := shortDir(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "identity.enc"), []byte("not an identity"), 0o600))
	stdout, stderr, failed := startDaemon(t, dir, "KD_INCOGNITO=1")
	require.False(t, failed, stderr)
	require.Contains(t, stdout, `"fingerprint"`)
}
