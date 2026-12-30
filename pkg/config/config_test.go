// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.
//
// ABOUTME: Unit tests for the config package.
// ABOUTME: Verifies env-var overrides and flag binding for all Config fields.

package config

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/internal/fp"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/stretchr/testify/require"
)

func TestApplyEnvOverrides_PassphraseProtect(t *testing.T) {
	t.Setenv("KD_PASSPHRASE_PROTECT", "1")

	cfg := DefaultConfig()
	applyEnvOverrides(&cfg)

	require.True(t, cfg.PassphraseProtect, "KD_PASSPHRASE_PROTECT=1 must set PassphraseProtect")
}

func TestApplyEnvOverrides_PassphraseProtect_LongPrefix(t *testing.T) {
	t.Setenv("KEIBIDROP_PASSPHRASE_PROTECT", "1")

	cfg := DefaultConfig()
	applyEnvOverrides(&cfg)

	require.True(t, cfg.PassphraseProtect, "KEIBIDROP_PASSPHRASE_PROTECT=1 must set PassphraseProtect")
}

func TestApplyEnvOverrides_DefaultsNotSet(t *testing.T) {
	cfg := DefaultConfig()
	applyEnvOverrides(&cfg)

	require.False(t, cfg.PassphraseProtect, "PassphraseProtect must be false when env var not set")
}

// TestSaveLoad_PrefetchOnOpenPersists verifies on-demand/prefetch toggle
// survives Save+Load. Save must WRITE it, not just Load read it, else UI toggle
// silently resets to on-demand next session.
func TestSaveLoad_PrefetchOnOpenPersists(t *testing.T) {
	t.Setenv("KEIBIDROP_CONFIG_DIR", t.TempDir())

	// Prefetch is opt-in. It saturates constrained and relay links and
	// freezes seeks, so the default stays on-demand.
	require.False(t, DefaultConfig().PrefetchOnOpen, "default PrefetchOnOpen must be false")
	require.Zero(t, DefaultConfig().PrefetchAutoMB, "default PrefetchAutoMB must be 0")

	cfg := DefaultConfig()
	cfg.PrefetchOnOpen = true
	cfg.LiveCollab = true
	cfg.PrefetchAutoMB = 250
	require.NoError(t, save(cfg))

	// A fresh Load proves Save wrote all three, not just read them.
	testkit.Run(t, func() error {
		got := testkit.Must(Load())
		return fp.All(
			fp.True("prefetch_on_open persisted", got.PrefetchOnOpen),
			fp.True("live_collab persisted", got.LiveCollab),
			fp.Equal("prefetch_auto_mb persisted", got.PrefetchAutoMB, 250),
		)
	})
}

// TestReadAheadWindowMB_DefaultAndOverride verifies the read-ahead window is on
// by default, so video does not stall over a high-RTT link. The env override is
// the WAN-benchmark A/B knob.
func TestReadAheadWindowMB_DefaultAndOverride(t *testing.T) {
	require.Equal(t, 64, DefaultConfig().ReadAheadWindowMB, "default ReadAheadWindowMB must be 64")

	// Env override to a larger window, for example a fat link.
	t.Run("override", func(t *testing.T) {
		t.Setenv("KEIBIDROP_READ_AHEAD_WINDOW_MB", "128")
		cfg := DefaultConfig()
		applyEnvOverrides(&cfg)
		require.Equal(t, 128, cfg.ReadAheadWindowMB, "ReadAheadWindowMB must be 128 from env")
	})

	// Env override to 0 disables read-ahead. This is the benchmark baseline.
	t.Run("disable", func(t *testing.T) {
		t.Setenv("KEIBIDROP_READ_AHEAD_WINDOW_MB", "0")
		cfg := DefaultConfig()
		applyEnvOverrides(&cfg)
		require.Equal(t, 0, cfg.ReadAheadWindowMB, "ReadAheadWindowMB must be 0 from env")
	})
}

// TestSaveLoad_ReadAheadWindowPersists verifies read-ahead window survives
// Save+Load. Save must WRITE it, not just Load read it.
func TestSaveLoad_ReadAheadWindowPersists(t *testing.T) {
	t.Setenv("KEIBIDROP_CONFIG_DIR", t.TempDir())

	cfg := DefaultConfig()
	cfg.ReadAheadWindowMB = 96
	require.NoError(t, save(cfg))

	testkit.Run(t, func() error {
		got := testkit.Must(Load())
		return fp.Equal("read_ahead_window_mb persisted", got.ReadAheadWindowMB, 96)
	})
}

// What the environment says holds for one run. The settings used to be saved as
// Load gave them, so any change in the app wrote KD_INCOGNITO=1, KD_NO_FUSE=1 and
// a test relay into the file for good.
func TestUpdate_SavesOneSettingAndNothingOfThisRun(t *testing.T) {
	t.Setenv("KEIBIDROP_CONFIG_DIR", t.TempDir())
	require.NoError(t, Update(func(c *Config) error { c.SavePath = "relative/folder"; return nil }))
	for k, v := range map[string]string{
		"KD_INCOGNITO": "1", "KD_NO_FUSE": "1", "KD_RELAY": "http://127.0.0.1:9", "KD_SAVE_PATH": t.TempDir(), "KD_LOCAL": "1",
		"KD_AUTO_CONNECT_PEER": "Bob", "KD_INBOUND_PORT": "26123",
	} {
		t.Setenv(k, v)
	}
	before, err := fromFile()
	require.NoError(t, err)
	require.NoError(t, Update(func(c *Config) error { c.Usage = "mine"; return nil }))

	after, err := fromFile()
	require.NoError(t, err)
	before.Usage = "mine"
	require.Equal(t, before, after)
	thisRun, err := Load()
	require.NoError(t, err)
	require.True(t, thisRun.Incognito && thisRun.NoFUSE && thisRun.Local, "this run still has them")
}

// A line with one wrong character used to cost the whole file: the app ran on
// the defaults, and the next change of a setting wrote those over it.
func TestUpdate_LeavesAFileItCannotRead(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KEIBIDROP_CONFIG_DIR", dir)
	path := filepath.Join(dir, "config.toml")
	handEdited := []byte("incognito = true\nsave_path = \"C:\\Users\\Kai\"\n")
	require.NoError(t, os.WriteFile(path, handEdited, 0o600))
	err := Update(func(c *Config) error { c.Usage = "mine"; return nil })
	require.ErrorContains(t, err, path)
	refused := errors.New("not this value")
	require.NoError(t, os.WriteFile(path, []byte("incognito = true\n"), 0o600))
	require.ErrorIs(t, Update(func(c *Config) error { c.Incognito = false; return refused }), refused)
	left, err := fromFile()
	require.NoError(t, err)
	require.True(t, left.Incognito, "a refused change saves nothing")

	require.NoError(t, os.WriteFile(path, handEdited, 0o600))
	_ = Update(func(c *Config) error { c.Usage = "mine"; return nil })
	got, err := os.ReadFile(path) //nolint:gosec // a test's own file
	require.NoError(t, err)
	require.Equal(t, string(handEdited), string(got))
}

// Every setting survives a change of another one. push_on_write and
// passphrase_protect did not: the file was written without them.
func TestUpdate_KeepsEverySetting(t *testing.T) {
	t.Setenv("KEIBIDROP_CONFIG_DIR", t.TempDir())
	want := DefaultConfig()
	v := reflect.ValueOf(&want).Elem()
	for i := range v.NumField() {
		if v.Type().Field(i).Tag.Get("toml") == "-" {
			continue
		}
		switch f := v.Field(i); f.Kind() { //nolint:exhaustive // the kinds a setting has
		case reflect.Bool:
			f.SetBool(!f.Bool())
		case reflect.Int:
			f.SetInt(f.Int() + 7)
		case reflect.String:
			f.SetString("text \"quoted\" \\ in " + v.Type().Field(i).Name)
		default:
			t.Fatalf("%s: a kind this test does not know", v.Type().Field(i).Name)
		}
	}
	require.NoError(t, Update(func(c *Config) error { *c = want; return nil }))
	require.NoError(t, Update(func(*Config) error { return nil }))
	got, err := fromFile()
	require.NoError(t, err)
	require.Equal(t, want, got)
}

// A config file that is a link, as people with dotfiles have it, stays one.
func TestUpdate_FollowsALink(t *testing.T) {
	dir, elsewhere := t.TempDir(), filepath.Join(t.TempDir(), "keibidrop.toml")
	t.Setenv("KEIBIDROP_CONFIG_DIR", dir)
	require.NoError(t, os.WriteFile(elsewhere, []byte("usage = \"work\"\n"), 0o600))
	link := filepath.Join(dir, "config.toml")
	if err := os.Symlink(elsewhere, link); err != nil {
		t.Skip("no links here:", err)
	}
	require.NoError(t, Update(func(c *Config) error { c.NoFUSE = true; return nil }))
	info, err := os.Lstat(link)
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&os.ModeSymlink)
	got, err := fromFile()
	require.NoError(t, err)
	require.True(t, got.NoFUSE)
	require.Equal(t, "work", got.Usage)
}

// An empty save_path or mount_path in the file used to resolve to the working
// directory (filepath.Abs of ""); the platform default stands in instead.
func TestLoad_EmptyPathsFallBackToDefaults(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KEIBIDROP_CONFIG_DIR", dir)
	t.Setenv("TO_SAVE_PATH", "")
	t.Setenv("KD_SAVE_PATH", "")
	t.Setenv("TO_MOUNT_PATH", "")
	t.Setenv("KD_MOUNT_PATH", "")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("save_path = \"\"\nmount_path = \"\"\n"), 0o644))
	got, err := Load()
	require.NoError(t, err)
	require.Equal(t, DefaultConfig().SavePath, got.SavePath)
	require.Equal(t, DefaultConfig().MountPath, got.MountPath)
}

func TestDirectoriesToEnsure_SkipsMountPathOnWindows(t *testing.T) {
	cfg := Config{SavePath: "/save", MountPath: "/mnt", LogFile: "/logs/kd.log"}

	win := directoriesToEnsure(cfg, "windows")
	other := directoriesToEnsure(cfg, "linux")

	// Steps, not All. Both checks were t.Fatalf, and the second indexes a slice
	// the first does not prove non-empty.
	testkit.Run(t, func() error {
		return fp.Steps(
			func() error {
				return fp.Each("windows dirs", win, func(d string) error {
					return fp.NotEqual("must not pre-create mount_path", d, cfg.MountPath)
				})
			},
			func() error {
				return fp.Equal("non-windows creates mount_path", other[len(other)-1], cfg.MountPath)
			},
		)
	})
}

// One default pair meant the second surface to start could not bind. The app
// keeps the old pair.
func TestUseAgentPorts_MovesOnlyTheUnchosenDefaults(t *testing.T) {
	cfg := DefaultConfig()
	UseAgentPorts(&cfg)

	require.Equal(t, AgentInboundPort, cfg.InboundPort)
	require.Equal(t, AgentOutboundPort, cfg.OutboundPort)
	require.NotEqual(t, InboundPort, cfg.InboundPort, "agent and app still share the inbound port")
	require.NotEqual(t, OutboundPort, cfg.OutboundPort, "agent and app still share the outbound port")
	require.True(t, ValidPeerPort(cfg.InboundPort))
	require.True(t, ValidPeerPort(cfg.OutboundPort))
}

// No two surfaces may fall back to the same pair.
func TestSurfacePorts_NoTwoSurfacesShareADefault(t *testing.T) {
	pairs := map[string][2]int{
		"app":   {InboundPort, OutboundPort},
		"agent": {AgentInboundPort, AgentOutboundPort},
		"mcp":   {MCPInboundPort, MCPOutboundPort},
	}

	seen := map[int]string{}
	for surface, pair := range pairs {
		for _, port := range pair {
			if other, taken := seen[port]; taken {
				t.Fatalf("%s and %s both default to port %d", surface, other, port)
			}
			seen[port] = surface
			require.True(t, ValidPeerPort(port), "%s port %d is outside 26000-27000", surface, port)
		}
	}
}

// A NAS that forwards 26500 keeps something listening there.
func TestUseAgentPorts_LeavesAChosenPortAlone(t *testing.T) {
	cfg := DefaultConfig()
	cfg.InboundPort = 26500
	cfg.OutboundPort = 26501
	UseAgentPorts(&cfg)

	require.Equal(t, 26500, cfg.InboundPort)
	require.Equal(t, 26501, cfg.OutboundPort)
}

// The environment is the documented knob, so what it asks for has to survive.
func TestUseAgentPorts_EnvironmentWins(t *testing.T) {
	t.Setenv("KD_INBOUND_PORT", "26431")
	t.Setenv("KD_OUTBOUND_PORT", "26432")

	cfg := DefaultConfig()
	UseAgentPorts(&cfg)

	require.Equal(t, InboundPort, cfg.InboundPort)
	require.Equal(t, OutboundPort, cfg.OutboundPort)
}

// The WebRTC lane's two knobs (0.6.0): on by default with the built-in STUN
// server, off with KD_RTC=0, another server list or none with KD_STUN.
func TestApplyEnvOverrides_RTCAndSTUN(t *testing.T) {
	cfg := DefaultConfig()
	require.True(t, cfg.RTC, "the WebRTC lane is on by default")
	require.Empty(t, cfg.STUN, "an empty stun means the built-in server")

	t.Setenv("KD_RTC", "0")
	t.Setenv("KD_STUN", "off")
	applyEnvOverrides(&cfg)
	require.False(t, cfg.RTC, "KD_RTC=0 must turn the lane off")
	require.Equal(t, "off", cfg.STUN)

	t.Setenv("KD_RTC", "")
	t.Setenv("KD_STUN", "")
	t.Setenv("KEIBIDROP_RTC", "false")
	t.Setenv("KEIBIDROP_STUN", "stun:a.example:3478,stun:b.example:3478")
	cfg = DefaultConfig()
	applyEnvOverrides(&cfg)
	require.False(t, cfg.RTC, "KEIBIDROP_RTC=false must turn the lane off")
	require.Equal(t, "stun:a.example:3478,stun:b.example:3478", cfg.STUN)
}

// Save must write rtc and stun, not only Load read them, or a choice made in
// the file is lost the next time the app saves another setting.
func TestSaveLoad_RTCAndSTUNPersist(t *testing.T) {
	t.Setenv("KEIBIDROP_CONFIG_DIR", t.TempDir())
	t.Setenv("KD_RTC", "")
	t.Setenv("KD_STUN", "")

	cfg := DefaultConfig()
	cfg.RTC = false
	cfg.STUN = "stun:a.example:3478"
	require.NoError(t, save(cfg))

	loaded, err := Load()
	require.NoError(t, err)
	require.False(t, loaded.RTC, "rtc = false must survive Save and Load")
	require.Equal(t, "stun:a.example:3478", loaded.STUN)
}

// The compression switch: on by default, off with KD_COMPRESSION=off or
// KEIBIDROP_COMPRESSION=off, the same words as rtc.
func TestApplyEnvOverrides_Compression(t *testing.T) {
	t.Setenv("KD_COMPRESSION", "")
	t.Setenv("KEIBIDROP_COMPRESSION", "")
	cfg := DefaultConfig()
	require.True(t, cfg.Compression, "compression is on by default")
	applyEnvOverrides(&cfg)
	require.True(t, cfg.Compression, "no variable keeps the default")

	t.Setenv("KD_COMPRESSION", "off")
	applyEnvOverrides(&cfg)
	require.False(t, cfg.Compression, "KD_COMPRESSION=off must turn it off")

	t.Setenv("KD_COMPRESSION", "")
	t.Setenv("KEIBIDROP_COMPRESSION", "on")
	applyEnvOverrides(&cfg)
	require.True(t, cfg.Compression, "KEIBIDROP_COMPRESSION=on must turn it on")
}

// With no variable set, the file decides: a file without the line (every
// file 0.5.x wrote) gets the default, compression = false stays off.
func TestLoad_CompressionFromTheFile(t *testing.T) {
	t.Setenv("KD_COMPRESSION", "")
	t.Setenv("KEIBIDROP_COMPRESSION", "")
	for _, c := range []struct {
		name, line string
		want       bool
	}{
		{"no line", "", true},
		{"false", "compression = false\n", false},
		{"true", "compression = true\n", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("KEIBIDROP_CONFIG_DIR", dir)
			body := "relay = \"https://relay.example\"\n" + c.line
			require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0o600))
			cfg, err := Load()
			require.NoError(t, err)
			require.Equal(t, c.want, cfg.Compression)
		})
	}
}

// Save must write compression, not only Load read it: the override survives.
func TestSaveLoad_CompressionPersists(t *testing.T) {
	t.Setenv("KEIBIDROP_CONFIG_DIR", t.TempDir())
	t.Setenv("KD_COMPRESSION", "")
	t.Setenv("KEIBIDROP_COMPRESSION", "")

	for _, on := range []bool{false, true} {
		cfg := DefaultConfig()
		cfg.Compression = on
		require.NoError(t, save(cfg))

		loaded, err := Load()
		require.NoError(t, err)
		require.Equal(t, on, loaded.Compression, "compression = %v must survive Save and Load", on)
	}
}
