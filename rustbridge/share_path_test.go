//go:build cgo

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/pkg/config"
	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
	"github.com/KeibiSoft/KeibiDrop/pkg/logic/common"
	"github.com/stretchr/testify/require"
)

// The app opens and shows share_path as the engine gives it, so the engine's
// answer must carry it, next to the unchanged mount_path.
func TestConfigText_CarriesTheSharePath(t *testing.T) {
	mount := filepath.Join(t.TempDir(), "Mount")
	lines := configLines(configText(config.Config{MountPath: mount}, mount))
	if lines["mount_path"] != mount {
		t.Errorf("mount_path = %q, want %q", lines["mount_path"], mount)
	}
	if want := filepath.Join(mount, filesystem.ShareFolder); lines["share_path"] != want {
		t.Errorf("share_path = %q, want %q", lines["share_path"], want)
	}
}

// When the engine mounts somewhere else than the setting (on Windows, the next
// free drive), share_path follows the engine and mount_path stays the setting.
func TestConfigText_SharePathFollowsTheEngineMount(t *testing.T) {
	setting := filepath.Join(t.TempDir(), "T")
	engine := filepath.Join(t.TempDir(), "U")
	lines := configLines(configText(config.Config{MountPath: setting}, engine))
	if lines["mount_path"] != setting {
		t.Errorf("mount_path = %q, want the setting %q", lines["mount_path"], setting)
	}
	if want := filepath.Join(engine, filesystem.ShareFolder); lines["share_path"] != want {
		t.Errorf("share_path = %q, want %q", lines["share_path"], want)
	}
}

// A setting changed in the app is saved alone, and the engine goes on with what
// the environment gave this run.
func TestSaveSettings_KeepsTheEnvironmentOutOfTheFile(t *testing.T) {
	t.Setenv("KEIBIDROP_CONFIG_DIR", t.TempDir())
	t.Setenv("KD_STRICT", "1")
	t.Setenv("KEIBIDROP_LOCAL", "0")
	defer func(old *common.KeibiDrop) { kd = old }(kd)
	kd = &common.KeibiDrop{}
	require.Zero(t, saveSettings(func(c *config.Config) error { c.ShareReadOnly = true; return nil }))
	require.True(t, kd.ShareReadOnly)
	require.True(t, kd.StrictMode, "KD_STRICT=1 holds for this run")

	t.Setenv("KD_STRICT", "")
	next, err := config.Load()
	require.NoError(t, err)
	require.True(t, next.ShareReadOnly)
	require.False(t, next.StrictMode, "and not for the next one")
	require.Equal(t, "false", configLines(configText(next, ""))["local"], "0 means off")
}

func configLines(text string) map[string]string {
	lines := map[string]string{}
	for _, l := range strings.Split(text, "\n") {
		if k, v, ok := strings.Cut(l, "="); ok {
			lines[k] = v
		}
	}
	return lines
}

func TestMountBackendText(t *testing.T) {
	got := mountBackendText(filesystem.BackendFSKit, filesystem.HintEnableModule)
	if got != "backend=fskit\nhint=enable-module" {
		t.Errorf("mountBackendText = %q", got)
	}
	if got := mountBackendText(filesystem.BackendNone, filesystem.HintNone); got != "backend=\nhint=" {
		t.Errorf("mountBackendText(none) = %q", got)
	}
}
