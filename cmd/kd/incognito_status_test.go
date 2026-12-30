// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: kd incognito and kd show config give the same answer, and it is the
// ABOUTME: identity in use, after any start and any toggle (issue 244).

package main

import (
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/KeibiSoft/KeibiDrop/pkg/logic/common"
)

// requireStatus checks both commands through ask.
func requireStatus(t *testing.T, ask func(cmd string, args ...string) Response, incognito, mode string) {
	t.Helper()
	field := func(name, cmd string, args ...string) any {
		t.Helper()
		resp := ask(cmd, args...)
		require.True(t, resp.OK, resp.Error)
		var data map[string]any
		require.NoError(t, json.Unmarshal(resp.Data, &data))
		return data[name]
	}
	require.Equal(t, incognito, field("incognito", "incognito"), "kd incognito")
	require.Equal(t, incognito, field("incognito", "show", "config"), "kd show config")
	require.Equal(t, mode, field("identity_mode", "show", "config"), "kd show config")
}

func TestIncognitoStatus_ADaemonStartedIncognito(t *testing.T) {
	dir := shortDir(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	cmd := daemonCommand(ctx, dir, "KD_INCOGNITO=1")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { cancel(); _ = cmd.Wait() })

	ask := func(name string, args ...string) Response {
		var conn net.Conn
		require.Eventually(t, func() (up bool) {
			var err error
			conn, err = net.Dial("unix", filepath.Join(dir, "s"))
			return err == nil
		}, 30*time.Second, 20*time.Millisecond, "the daemon is not up")
		defer conn.Close()
		require.NoError(t, json.NewEncoder(conn).Encode(Request{Command: name, Args: args}))
		var resp Response
		require.NoError(t, json.NewDecoder(conn).Decode(&resp))
		return resp
	}
	requireStatus(t, ask, "true", "ephemeral")
	require.True(t, ask("incognito", "off").OK)
	requireStatus(t, ask, "false", "persistent")
}

func TestIncognitoStatus_FollowsTheToggle(t *testing.T) {
	dir := shortDir(t)
	t.Setenv("KEIBIDROP_CONFIG_DIR", dir)
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/nonexistent")
	kd := newTestKD(t)
	require.NoError(t, kd.EnablePersistentIdentity(dir, common.EnableOpts{}))
	ask := func(name string, args ...string) Response { return dispatchTest(kd, name, args...) }

	requireStatus(t, ask, "false", "persistent")
	require.True(t, ask("incognito", "on").OK)
	requireStatus(t, ask, "true", "ephemeral")
	require.True(t, ask("incognito", "off").OK)
	requireStatus(t, ask, "false", "persistent")
}
