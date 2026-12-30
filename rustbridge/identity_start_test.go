//go:build cgo

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: The app does not start under a temporary code when this device has a
// ABOUTME: saved identity, and the stopped engine leaves its port free for Retry.

package main

import (
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/config"
	"github.com/KeibiSoft/KeibiDrop/pkg/logic/common"
	"github.com/stretchr/testify/require"
)

func TestStartIdentity_ADamagedOneStopsTheApp(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KEIBIDROP_CONFIG_DIR", dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "identity.enc"), []byte("not an identity"), 0o600))
	relay, err := url.Parse("http://127.0.0.1:9")
	require.NoError(t, err)
	port := 26941
	engine, err := common.NewKeibiDrop(t.Context(), testkit.TestLogger(t), false, relay, port, port+1, t.TempDir(), t.TempDir(), false, false)
	require.NoError(t, err)

	err = startIdentity(engine, config.Config{PassphraseProtect: true})
	require.Error(t, err)
	require.True(t, strings.HasPrefix(err.Error(), "identity_unusable:"), err.Error())
	require.NotContains(t, err.Error(), "KD_INCOGNITO", "the window has no such switch")

	again, err := net.Listen("tcp", net.JoinHostPort("::", strconv.Itoa(port)))
	require.NoError(t, err, "Retry needs the port")
	require.NoError(t, again.Close())
}
