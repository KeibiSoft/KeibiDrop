// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/internal/kdlink/config"
	"github.com/KeibiSoft/KeibiDrop/internal/kdlink/mailbox"
	"github.com/stretchr/testify/require"
)

// setupKdlinkPeer does what `kdlink setup peer` does, into home.
func setupKdlinkPeer(t *testing.T, home, shared, name string) {
	t.Helper()
	cfg := &config.Config{Role: config.RolePeer, Name: name, Shared: shared}
	require.NoError(t, (mailbox.Box{Root: cfg.PeerBox(name)}).SetupPeer())
	require.NoError(t, cfg.Save(home))
}

// Two agents, each with its kdmcp, message each other through one shared
// folder.
func TestKdlinkTools_SendReadCheckBetweenTwoPeers(t *testing.T) {
	shared, alice, bob := t.TempDir(), t.TempDir(), t.TempDir()
	setupKdlinkPeer(t, alice, shared, "alice")
	setupKdlinkPeer(t, bob, shared, "bob")
	h := &handler{}

	t.Setenv("KDLINK_HOME", alice)
	res, terr := h.invoke("kdlink_send", json.RawMessage(`{"to":"bob","subject":"hello over KeibiDrop","body":"the body"}`))
	require.Nil(t, terr)
	require.NotEmpty(t, res.(map[string]any)["sent"])

	t.Setenv("KDLINK_HOME", bob)
	res, terr = h.invoke("kdlink_read", nil)
	require.Nil(t, terr)
	msgs := res.(map[string]any)["messages"].([]map[string]string)
	require.Len(t, msgs, 1)
	require.Contains(t, msgs[0]["text"], "hello over KeibiDrop")
	require.Contains(t, msgs[0]["text"], "the body")

	res, terr = h.invoke("kdlink_check", nil)
	require.Nil(t, terr)
	require.Contains(t, strings.Join(res.(map[string]any)["lines"].([]string), "\n"), "peer alice")
}

func TestKdlinkTools_NotSetUpIsNotFound(t *testing.T) {
	t.Setenv("KDLINK_HOME", t.TempDir())
	_, terr := (&handler{}).invoke("kdlink_read", nil)
	require.NotNil(t, terr)
	require.Equal(t, codeNotFound, terr.Code)
}

func TestKdlinkTools_InTheCatalogue(t *testing.T) {
	names := map[string]bool{}
	for _, d := range append(tools(), kdlinkTools()...) {
		require.False(t, names[d.Name], "duplicate tool %s", d.Name)
		names[d.Name] = true
	}
	for _, n := range []string{"kdlink_send", "kdlink_read", "kdlink_wait", "kdlink_check"} {
		require.True(t, names[n], n)
	}
}
