// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: kdmcp takes compression from config.toml, as kd and the desktop app
// ABOUTME: do: a file with no line gets the default, compression = false is off.

package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/pkg/codec"
	"github.com/stretchr/testify/require"
)

// freePeerPort returns a TCP port in the peer range that nothing listens on.
func freePeerPort(t *testing.T, low, high int) int {
	t.Helper()
	for port := low; port <= high; port++ {
		ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
		if err == nil {
			_ = ln.Close()
			return port
		}
	}
	t.Fatalf("no free port in %d..%d", low, high)
	return 0
}

// peerEnv points newPeer at dir and at a relay that answers 404 to everything.
func peerEnv(t *testing.T, dir string, incognito bool) {
	t.Helper()
	relay := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(relay.Close)
	for k, v := range map[string]string{
		"KEIBIDROP_CONFIG_DIR":  dir,
		"KD_COMPRESSION":        "",
		"KEIBIDROP_COMPRESSION": "",
		"KD_INCOGNITO":          strconv.FormatBool(incognito),
		"KD_NO_FUSE":            "1",
		"KD_RELAY":              relay.URL,
		"KD_SAVE_PATH":          filepath.Join(dir, "save"),
		"KD_MOUNT_PATH":         filepath.Join(dir, "mount"),
		"KD_INBOX_PATH":         filepath.Join(dir, "inbox"),
		"KD_LOG_FILE":           filepath.Join(dir, "kdmcp.log"),
		"KD_INBOUND_PORT":       strconv.Itoa(freePeerPort(t, 26900, 26949)),
		"KD_OUTBOUND_PORT":      strconv.Itoa(freePeerPort(t, 26950, 26999)),
	} {
		t.Setenv(k, v)
	}
}

// An agent that works under a temporary code cannot be found by the person's
// friends, and nothing says so: the server stops and names the cause.
func TestNewPeer_StopsOnASavedIdentityItCannotUse(t *testing.T) {
	dir := t.TempDir()
	peerEnv(t, dir, false)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "identity.enc"), []byte("not an identity"), 0o600))
	_, err := newPeer(t.Context())
	require.ErrorContains(t, err, "identity.enc")
}

// Each case starts the switch at the opposite value, so only newPeer can set
// it right. The relay answers 404 to everything, so nothing leaves the host.
func TestNewPeer_CompressionFollowsTheConfigFile(t *testing.T) {
	old := codec.Enabled()
	t.Cleanup(func() { codec.SetEnabled(old) })

	for _, c := range []struct {
		name, line string
		want       bool
	}{
		{"no line", "", true},
		{"false", "compression = false\n", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			peerEnv(t, dir, true)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(c.line), 0o600))
			codec.SetEnabled(!c.want)

			ctx, cancel := context.WithCancel(context.Background())
			p, err := newPeer(ctx)
			require.NoError(t, err)
			t.Cleanup(func() {
				// The end that kdmcp runs: it closes the log file, so the
				// TempDir can go on Windows too. Then wait for Run.
				p.shutdown()
				// A second close of a closed file says so. This holds on every
				// system, also where an open file can be deleted.
				if p.logFile == nil {
					t.Errorf("newPeer opened no log file")
				} else if err := p.logFile.Close(); !errors.Is(err, os.ErrClosed) {
					t.Errorf("shutdown left the log file open: a second close gave %v", err)
				}
				p.kd.ShutdownAndWait(10 * time.Second)
				cancel()
			})
			require.Equal(t, c.want, codec.Enabled(), "the switch after kdmcp read %q", c.line)
		})
	}
}
