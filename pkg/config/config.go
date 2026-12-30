// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

package config

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"github.com/BurntSushi/toml"

	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
)

// Config holds all user-configurable settings.
// Values resolve in this order: built-in defaults, config file, environment variables.
type Config struct {
	Relay               string `toml:"relay"`
	SavePath            string `toml:"save_path"`
	MountPath           string `toml:"mount_path"`
	LogFile             string `toml:"log_file"`
	InboundPort         int    `toml:"inbound_port"`
	OutboundPort        int    `toml:"outbound_port"`
	BridgeAddr          string `toml:"bridge_addr"` // TCP bridge relay address
	StrictMode          bool   `toml:"strict_mode"` // Disable data relay fallback
	NoFUSE              bool   `toml:"no_fuse"`
	Incognito           bool   `toml:"incognito"`
	PrefetchOnOpen      bool   `toml:"prefetch_on_open"`
	PrefetchAutoMB      int    `toml:"prefetch_auto_mb"`     // Prefetch files at or above this many MB. Default 0 is off because prefetch saturates slow links and starves seeks.
	ReadAheadWindowMB   int    `toml:"read_ahead_window_mb"` // Cap in MB for sequential read-ahead; prevents stalls at block boundaries on high-RTT links. Self-tunes below the cap. Default 64; 0 disables.
	PushOnWrite         bool   `toml:"push_on_write"`
	LiveCollab          bool   `toml:"live_collab"`           // Show peers' same-size in-place edits live (macFUSE auto_cache); risks local mmap-write integrity (git).
	PassphraseProtect   bool   `toml:"passphrase_protect"`    // Enable Tier 2 identity at-rest encryption with an Argon2id passphrase.
	ScanSharedOnStart   bool   `toml:"scan_shared_on_start"`  // Announce files already in save_path when a session starts.
	RescanSharedSeconds int    `toml:"rescan_shared_seconds"` // With scan_shared_on_start: re-walk save_path this often while a session runs. 0 = off.
	AutoConnectPeer     string `toml:"auto_connect_peer"`     // Saved contact (name or fingerprint) to connect to on startup, with retry.
	ShareReadOnly       bool   `toml:"share_read_only"`       // Refuse every peer mutation of this node's data (origin-enforced).
	MountReadOnly       bool   `toml:"mount_read_only"`       // Local FUSE mount returns EROFS on write ops. Keeps the local view equal to the origin.
	PreserveMetadata    bool   `toml:"preserve_metadata"`     // Apply the origin's mode and timestamps to files saved on disk.
	UpdateCheck         bool   `toml:"update_check"`          // Fetch the newest version number from keibidrop.com at start and show a notice when this build is older.
	// InboxPath is where a friend's send lands. Usage is the first-run wizard's
	// answer (mine, friends or work) and sets a new contact's trust; empty
	// means the wizard has not run.
	InboxPath string `toml:"inbox_path"`
	Usage     string `toml:"usage"`
	// RTC offers the WebRTC lane to a friend in a browser; false keeps the
	// bridge. STUN names the lane's STUN servers: empty is the build's default,
	// "off" is none.
	RTC  bool   `toml:"rtc"`
	STUN string `toml:"stun"`
	// Compression packs file bytes on the wire for friends that decode them;
	// on by default, and the governor decides when packing pays. Off advertises
	// no codec and sends raw frames, and still reads packed ones.
	Compression bool `toml:"compression"`
	// Local keeps pairing and sessions on the local network, with no relay. It
	// holds for one run, so the environment sets it and the file never has it.
	Local bool `toml:"-"`
}

// DefaultInboxPath is where a friend's send lands when nothing else is set:
// ~/Downloads/KeibiDrop on every desktop.
func DefaultInboxPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Downloads", "KeibiDrop")
}

const DefaultRelay = "https://keibidroprelay.keibisoft.com/"
const DefaultBridge = "bridge.keibisoft.com:26600"

// WindowsMountDrive is the drive KeibiDrop mounts on Windows by default. When
// that drive is in use, the mount takes the next free drive (FreeMountPoint in
// pkg/filesystem).
const WindowsMountDrive = `T:\`

// defaultMountPath is the mount point of a new install: the drive on Windows,
// a folder in the home folder on the other systems.
func defaultMountPath(goos, home string) string {
	if goos == "windows" {
		return WindowsMountDrive
	}
	return filepath.Join(home, "KeibiDrop", "Mount")
}

// savedMountPath is the mount point a config file gives. A Windows install that
// still has the old default home\KeibiDrop\Mount moves to the drive; any other
// saved value stays.
func savedMountPath(goos, saved, home string) string {
	if goos == "windows" && saved != "" &&
		strings.EqualFold(filepath.Clean(saved), filepath.Join(home, "KeibiDrop", "Mount")) {
		return WindowsMountDrive
	}
	return saved
}

// DefaultConfig returns platform-aware defaults.
func DefaultConfig() Config {
	home, _ := os.UserHomeDir()
	cfg := Config{
		Relay:               DefaultRelay,
		SavePath:            filepath.Join(home, "KeibiDrop", "Received"),
		MountPath:           defaultMountPath(runtime.GOOS, home),
		InboundPort:         InboundPort,
		OutboundPort:        OutboundPort,
		BridgeAddr:          DefaultBridge,
		PrefetchAutoMB:      0,  // Off by default: prefetch saturates slow links and freezes seeks.
		ReadAheadWindowMB:   64, // On by default: prevents sequential-read stalls on high-RTT links.
		RescanSharedSeconds: 30, // A serving box picks up files that land mid-session.
		UpdateCheck:         true,
		InboxPath:           DefaultInboxPath(),
		RTC:                 true,
		Compression:         true,
	}
	switch {
	case os.Getenv("KEIBIDROP_CONFIG_DIR") != "":
		// A second instance on one machine (make run-bob, the test harness)
		// lives in its own config dir, so its log goes there too. Derived from
		// the platform home, every instance without a log_file of its own
		// appended to the same file, lines interleaved.
		cfg.LogFile = filepath.Join(ConfigDir(), "keibidrop.log")
	case runtime.GOOS == "darwin":
		cfg.LogFile = filepath.Join(home, "Library", "Logs", "KeibiDrop", "keibidrop.log")
	default:
		cfg.LogFile = filepath.Join(home, ".local", "share", "keibidrop", "keibidrop.log")
	}
	return cfg
}

// ConfigDir returns the config directory path (~/.config/keibidrop/).
// KEIBIDROP_CONFIG_DIR overrides it, so tests can run multiple instances on one machine.
func ConfigDir() string {
	if d := os.Getenv("KEIBIDROP_CONFIG_DIR"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "keibidrop")
}

// ConfigPath returns the config file path.
func ConfigPath() string {
	return filepath.Join(ConfigDir(), "config.toml")
}

// fromFile is what the config file says over the defaults, without the
// environment. A missing file is not an error.
func fromFile() (Config, error) {
	cfg := DefaultConfig()
	path := ConfigPath()
	if _, err := os.Stat(path); err != nil {
		return cfg, nil //nolint:nilerr // no file: the defaults apply
	}
	if _, err := toml.DecodeFile(path, &cfg); err != nil {
		return DefaultConfig(), fmt.Errorf("parse %s: %w", path, err)
	}
	home, _ := os.UserHomeDir()
	cfg.MountPath = savedMountPath(runtime.GOOS, cfg.MountPath, home)
	return cfg, nil
}

// Load reads the config file, if present, and applies environment variable overrides.
// A missing config file is not an error; defaults apply. To change a setting,
// call Update: what Load returns is for this run.
func Load() (Config, error) {
	cfg, err := fromFile()
	if err != nil {
		return cfg, err
	}

	// Overrides accept the KEIBIDROP_ prefix (Rust UI, CLI) and the KD_ prefix (kd daemon).
	applyEnvOverrides(&cfg)

	// An empty path in the file is no place to save: Abs below would make it
	// the working directory. The platform default stands in, so an install
	// always has a save folder and a mount point.
	def := DefaultConfig()
	if cfg.SavePath == "" {
		cfg.SavePath = def.SavePath
	}
	if cfg.MountPath == "" {
		cfg.MountPath = def.MountPath
	}
	if cfg.InboxPath == "" {
		cfg.InboxPath = def.InboxPath
	}
	if abs, err := filepath.Abs(cfg.InboxPath); err == nil {
		cfg.InboxPath = abs
	}

	// Resolve relative paths to absolute.
	if cfg.SavePath != "" {
		if abs, err := filepath.Abs(cfg.SavePath); err == nil {
			cfg.SavePath = abs
		}
	}
	if cfg.MountPath != "" {
		if abs, err := filepath.Abs(cfg.MountPath); err == nil {
			cfg.MountPath = abs
		}
	}
	if cfg.LogFile != "" {
		if abs, err := filepath.Abs(cfg.LogFile); err == nil {
			cfg.LogFile = abs
		}
	}

	return cfg, nil
}

// UseSurfacePorts moves a config off the app's default port pair on to another
// surface's. Every surface reads the same config.toml, which the app writes with
// its own defaults, so a port still equal to the app default counts as unchosen.
// Anything else, and KD_INBOUND_PORT or KD_OUTBOUND_PORT, is left alone.
func UseSurfacePorts(cfg *Config, inbound, outbound int) {
	if cfg.InboundPort == InboundPort && envFirst("INBOUND_PORT", "KD_INBOUND_PORT") == "" {
		cfg.InboundPort = inbound
	}
	if cfg.OutboundPort == OutboundPort && envFirst("OUTBOUND_PORT", "KD_OUTBOUND_PORT") == "" {
		cfg.OutboundPort = outbound
	}
}

// UseAgentPorts is UseSurfacePorts for the kd agent.
func UseAgentPorts(cfg *Config) { UseSurfacePorts(cfg, AgentInboundPort, AgentOutboundPort) }

// UseMCPPorts is UseSurfacePorts for the MCP server.
func UseMCPPorts(cfg *Config) { UseSurfacePorts(cfg, MCPInboundPort, MCPOutboundPort) }

// EnsureDirectories creates save_path, the log directory, and, except on Windows, mount_path.
// WinFSP creates the mount point itself and rejects an existing path; libfuse and macFUSE require it.
func EnsureDirectories(cfg Config) error {
	for _, d := range directoriesToEnsure(cfg, runtime.GOOS) {
		if d == "" {
			continue
		}
		if err := os.MkdirAll(d, 0750); err != nil { // #nosec G301
			return fmt.Errorf("create directory %s: %w", d, err)
		}
	}
	return nil
}

// directoriesToEnsure returns the directories to create. The list excludes mount_path on Windows.
func directoriesToEnsure(cfg Config, goos string) []string {
	dirs := []string{cfg.SavePath, filepath.Dir(cfg.LogFile)}
	if goos != "windows" {
		dirs = append(dirs, cfg.MountPath)
	}
	return dirs
}

// WriteDefault creates a commented default config file at the standard path.
// It does nothing when the file exists.
func WriteDefault() error {
	path := ConfigPath()
	if _, err := os.Stat(path); err == nil {
		return nil // already exists
	}
	if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil { // #nosec G301
		return err
	}
	cfg := DefaultConfig()
	content := fmt.Sprintf(`# KeibiDrop configuration
# https://github.com/KeibiSoft/KeibiDrop
#
# Environment variables override these values.
# KEIBIDROP_RELAY, TO_SAVE_PATH, TO_MOUNT_PATH, etc.

# Relay server for peer discovery.
relay = %q

# Where received files are saved.
save_path = %q

# FUSE mount point (if FUSE is enabled).
mount_path = %q

# Log file path.
log_file = %q

# TCP ports for peer connections (must be in 26000-27000 range).
inbound_port = %d
outbound_port = %d

# Set to true to disable FUSE (faster for bulk file transfers).
# FUSE mode is better for real-time workspace sync.
no_fuse = %v

# Collaborative sync options (experimental).
# prefetch_on_open = false
# push_on_write = false
#
# live_collab: on macOS, enable the auto_cache mount option, which checks a
# file's time at each open. Default false: a peer's edit shows anyway, same
# byte length included, because KeibiDrop drops the kernel's cached copy of
# the file it accepted. auto_cache can corrupt files written via mmap (some
# databases), so leave it off unless an edit still shows late.
# On Linux and Windows this setting changes nothing.
# live_collab = false
#
# scan_shared_on_start: announce files already in save_path when a session
# starts, so a pre-populated folder appears on the peer without re-adding
# each file. Metadata only; content streams on demand.
# scan_shared_on_start = false
#
# rescan_shared_seconds: with scan_shared_on_start, re-walk save_path this
# often while a session runs and announce files that landed since the last
# pass. 0 turns it off.
# rescan_shared_seconds = 30
#
# auto_connect_peer: connect to this saved contact (name or fingerprint) on
# startup and keep retrying while the peer is offline. Requires a persistent
# identity and a saved contact (save-contact / add-contact).
# auto_connect_peer = ""
#
# share_read_only: refuse every peer mutation of this node's files, enforced
# on this node before disk. The share becomes one-way (peer reads only).
# Serving reads also avoid updating file access times (Linux O_NOATIME,
# Windows handle sentinel), so evidence atime stays the original.
# share_read_only = false
#
# mount_read_only: local FUSE mount returns EROFS on write ops. Without it a
# local write is kept in save_path and hides the origin's copy in the mount,
# with no error. Keep it on to read the origin and nothing else.
# mount_read_only = false
#
# preserve_metadata: when a received file completes on disk, apply the
# origin's permission bits and timestamps (mtime, atime) to the saved bytes.
# For forensics/evidence workflows where original timestamps must survive
# the transfer. Birth time stays view-only (not settable on most systems).
# Later reads follow the local filesystem's atime policy: for strict work,
# record stat+hashes right after transfer and keep save_path on a
# noatime/read-only mount during analysis. The announced origin times also
# stay recorded in the sync tracker, independent of disk.
# preserve_metadata = false
`, cfg.Relay, cfg.SavePath, cfg.MountPath, cfg.LogFile,
		cfg.InboundPort, cfg.OutboundPort, cfg.NoFUSE)

	return os.WriteFile(path, []byte(content), 0600) // #nosec G306
}

// updateMu makes one change at a time: the app saves from several threads.
var updateMu sync.Mutex

// Update changes the config file: change gets what the file says, and the result
// is saved. It is the only way to save a setting. The environment stays out,
// because it holds for one run: each setter used to save what Load gave it, so a
// start with KD_INCOGNITO=1 was saved for good with the next setting. When change
// returns an error, and when the file cannot be parsed, the file stays as it is.
func Update(change func(*Config) error) error {
	updateMu.Lock()
	defer updateMu.Unlock()
	cfg, err := fromFile()
	if err != nil {
		return fmt.Errorf("the settings file cannot be read, so nothing was saved: %w", err)
	}
	if err := change(&cfg); err != nil {
		return err
	}
	return save(cfg)
}

// save writes every setting to the config file, in one step.
func save(cfg Config) error {
	path := ConfigPath()
	if target, err := filepath.EvalSymlinks(path); err == nil {
		path = target // a file kept elsewhere stays there
	}
	content := fmt.Sprintf(`# KeibiDrop configuration
# https://keibidrop.com

# Relay server for peer discovery.
relay = %q

# Where received files are saved.
save_path = %q

# FUSE mount point (if FUSE is enabled).
mount_path = %q

# Log file path.
log_file = %q

# TCP ports for peer connections (must be in 26000-27000 range).
inbound_port = %d
outbound_port = %d

# Bridge relay address for fallback when direct P2P fails.
bridge_addr = %q

# Set to true to disable FUSE.
no_fuse = %v

# Set to true to disable data relay fallback (direct connections only).
# The same speed when a direct path works, and no relay speed limit; without
# a direct path the connection fails instead of using the relay.
strict_mode = %v

# Set to true to force ephemeral keys every session (no persistent identity).
incognito = %v

# FUSE download strategy (persisted so the choice survives restarts).
# prefetch_auto_mb: 0 (default) = pure on-demand: open instantly and fetch only
#   what's read; seeks stay responsive on any link. Set to N>0 to also background-
#   prefetch files >= N MB on open (sequential fill). Only do this on a fat link:
#   on a constrained or relayed connection the bulk prefetch saturates the pipe
#   and freezes interactive seeks.
# prefetch_on_open: force prefetch for ANY size (overrides prefetch_auto_mb).
prefetch_auto_mb = %v
prefetch_on_open = %v

# Predictive read-ahead window (MB) for on-demand reads: keep up to this many MB of
# upcoming 16 MiB blocks in flight on sequential access so streaming/video over a
# high-RTT link does not stall at each block boundary. Self-tuning under this cap
# (a slow reader stays well below it; a bulk reader pipelines the link); 0 disables.
read_ahead_window_mb = %v

# macOS only: enable the auto_cache mount option (default false). A peer's
# edit shows without it, same byte length included: KeibiDrop drops the
# kernel's cached copy of each file it accepts. auto_cache can corrupt files
# written via mmap (some databases). Linux/Windows: no effect.
live_collab = %v

# Announce files already in save_path when a session starts. Off by default:
# only files shared explicitly (or by the folder watcher) reach the peer. Set
# true to share a pre-populated folder: on connect, every file under save_path
# is announced to the peer (metadata only; content streams on demand).
scan_shared_on_start = %v

# Re-walk save_path this often (seconds) while a session runs and announce
# files that landed since the last pass. Needs scan_shared_on_start. 0 = off.
rescan_shared_seconds = %v

# Connect to this saved contact (name or fingerprint) on startup and keep
# retrying with backoff while the peer is offline. Empty = off. Requires a
# persistent identity (incognito off) and a contact saved via save-contact
# or add-contact.
auto_connect_peer = %q

# Refuse every peer mutation of this node's files (add/edit/delete/rename).
# Enforced on this node, before disk: the real read-only guarantee, and it
# works in no-FUSE mode too. The share becomes one-way: the peer reads, and
# their own shares to this node are refused while this is on. Serving reads
# also avoid updating file access times (Linux O_NOATIME, Windows handle
# sentinel), so evidence atime stays the original.
share_read_only = %v

# Present the local FUSE mount read-only: local write ops return EROFS.
# The mount shows save_path over the peer's files, so without this a local
# write hides the origin's copy with no error. share_read_only protects the
# origin; this protects what you see. No effect with no_fuse.
mount_read_only = %v

# Apply the origin's permission bits and timestamps (mtime, atime) to files
# saved on disk, once their content completes. For forensics/evidence
# workflows where original timestamps must survive the transfer. Birth time
# stays view-only (not settable on most systems). On Windows only the
# read-only permission bit applies. Later reads follow the local
# filesystem's atime policy: for strict work, record stat+hashes right
# after transfer and keep save_path on a noatime/read-only mount during
# analysis. The announced origin times also stay recorded in the sync
# tracker, independent of disk.
preserve_metadata = %v

# Fetch the newest version number from keibidrop.com at start and show a
# notice when this build is older. The request carries nothing about this
# install. Set false to disable.
update_check = %v

# Where a friend's send lands (the inbox). Each transfer is a full copy,
# resumable; a file that would overwrite one already there lands as
# "name (2).ext".
inbox_path = %q

# The first-run answer to "What is this for?": mine (my own devices: new
# contacts connect and send without a prompt), friends, or work (new contacts
# get a prompt once per session). Empty until the wizard has run.
usage = %q

# Offer the WebRTC lane to a friend in a browser: the page connects to this
# device directly, with nothing in between. false keeps the bridge for
# browsers. The environment overrides it: KD_RTC=0 or KEIBIDROP_RTC=0.
rtc = %v

# STUN servers for the WebRTC lane, comma separated (stun:host:port). Empty
# uses the built-in stun.keibidrop.com; "off" uses none, so only devices on
# the same network pair directly. The environment overrides it: KD_STUN or
# KEIBIDROP_STUN.
stun = %q

# Pack file bytes on the wire for friends whose KeibiDrop unpacks them (zstd
# per 512 KiB chunk, raw when it does not shrink; one core at most, half on
# battery). On by default. false: send raw frames and advertise no codec;
# packed frames from a friend are still read. The environment overrides it:
# KD_COMPRESSION=off or KEIBIDROP_COMPRESSION=off; KD_COMPRESSION_BUDGET sets
# the cores it may use.
compression = %v

# Send what a program writes in Teleport to the friend at once, in the
# background, and not only when it closes the file (experimental).
push_on_write = %v

# Encrypt the identity on disk with a passphrase (Argon2id). kd asks for it on a
# terminal at each start. It applies to an identity made while it is on.
passphrase_protect = %v
`, cfg.Relay, cfg.SavePath, cfg.MountPath, cfg.LogFile,
		cfg.InboundPort, cfg.OutboundPort, cfg.BridgeAddr,
		cfg.NoFUSE, cfg.StrictMode, cfg.Incognito, cfg.PrefetchAutoMB, cfg.PrefetchOnOpen, cfg.ReadAheadWindowMB, cfg.LiveCollab, cfg.ScanSharedOnStart, cfg.RescanSharedSeconds, cfg.AutoConnectPeer,
		cfg.ShareReadOnly, cfg.MountReadOnly, cfg.PreserveMetadata, cfg.UpdateCheck, cfg.InboxPath, cfg.Usage,
		cfg.RTC, cfg.STUN, cfg.Compression, cfg.PushOnWrite, cfg.PassphraseProtect)

	// A value that the file format cannot hold would make a file that no start reads.
	if _, err := toml.Decode(content, &Config{}); err != nil {
		return fmt.Errorf("a setting cannot be saved: %w", err)
	}
	return identity.WriteFileAtomic(path, []byte(content), 0600)
}

func applyEnvOverrides(cfg *Config) {
	if v := envFirst("KEIBIDROP_RELAY", "KD_RELAY"); v != "" {
		cfg.Relay = v
	}
	if v := envFirst("TO_SAVE_PATH", "KD_SAVE_PATH"); v != "" {
		cfg.SavePath = v
	}
	if v := envFirst("TO_MOUNT_PATH", "KD_MOUNT_PATH"); v != "" {
		cfg.MountPath = v
	}
	if v := envFirst("LOG_FILE", "KD_LOG_FILE"); v != "" {
		cfg.LogFile = v
	}
	if v := envFirst("INBOUND_PORT", "KD_INBOUND_PORT"); v != "" {
		if port, err := strconv.Atoi(v); err == nil {
			cfg.InboundPort = port
		}
	}
	if v := envFirst("OUTBOUND_PORT", "KD_OUTBOUND_PORT"); v != "" {
		if port, err := strconv.Atoi(v); err == nil {
			cfg.OutboundPort = port
		}
	}
	if v := envFirst("BRIDGE_ADDR", "KD_BRIDGE"); v != "" {
		cfg.BridgeAddr = v
	}
	if b, ok := EnvBool("STRICT_MODE", "KD_STRICT"); ok {
		cfg.StrictMode = b
	}
	if b, ok := EnvBool("NO_FUSE", "KD_NO_FUSE"); ok {
		cfg.NoFUSE = b
	}
	if b, ok := EnvBool("KEIBIDROP_INCOGNITO", "KD_INCOGNITO"); ok {
		cfg.Incognito = b
	}
	if b, ok := EnvBool("KEIBIDROP_PASSPHRASE_PROTECT", "KD_PASSPHRASE_PROTECT"); ok {
		cfg.PassphraseProtect = b
	}
	if b, ok := EnvBool("KEIBIDROP_PREFETCH_ON_OPEN", "PREFETCH_ON_OPEN_ENV"); ok {
		cfg.PrefetchOnOpen = b
	}
	if v := envFirst("KEIBIDROP_PREFETCH_AUTO_MB", "PREFETCH_AUTO_MB_ENV"); v != "" {
		if mb, err := strconv.Atoi(v); err == nil {
			cfg.PrefetchAutoMB = mb
		}
	}
	if v := envFirst("KEIBIDROP_READ_AHEAD_WINDOW_MB", "READ_AHEAD_WINDOW_MB_ENV"); v != "" {
		if mb, err := strconv.Atoi(v); err == nil {
			cfg.ReadAheadWindowMB = mb
		}
	}
	if b, ok := EnvBool("KEIBIDROP_PUSH_ON_WRITE", "PUSH_ON_WRITE_ENV"); ok {
		cfg.PushOnWrite = b
	}
	if b, ok := EnvBool("KEIBIDROP_LIVE_COLLAB", "LIVE_COLLAB_ENV"); ok {
		cfg.LiveCollab = b
	}
	if b, ok := EnvBool("KEIBIDROP_SCAN_SHARED_ON_START", "KD_SCAN_SHARED_ON_START"); ok {
		cfg.ScanSharedOnStart = b
	}
	if v := envFirst("KEIBIDROP_RESCAN_SHARED_SECONDS", "KD_RESCAN_SHARED_SECONDS"); v != "" {
		if s, err := strconv.Atoi(v); err == nil && s >= 0 {
			cfg.RescanSharedSeconds = s
		}
	}
	if v := envFirst("KEIBIDROP_AUTO_CONNECT_PEER", "KD_AUTO_CONNECT_PEER"); v != "" {
		cfg.AutoConnectPeer = v
	}
	if b, ok := EnvBool("KEIBIDROP_SHARE_READ_ONLY", "KD_SHARE_READ_ONLY"); ok {
		cfg.ShareReadOnly = b
	}
	if b, ok := EnvBool("KEIBIDROP_MOUNT_READ_ONLY", "KD_MOUNT_READ_ONLY"); ok {
		cfg.MountReadOnly = b
	}
	if b, ok := EnvBool("KEIBIDROP_PRESERVE_METADATA", "KD_PRESERVE_METADATA"); ok {
		cfg.PreserveMetadata = b
	}
	if v := envFirst("KEIBIDROP_INBOX_PATH", "KD_INBOX_PATH"); v != "" {
		cfg.InboxPath = v
	}
	if v := envFirst("KEIBIDROP_USAGE", "KD_USAGE"); v != "" {
		cfg.Usage = v
	}
	if b, ok := EnvBool("KEIBIDROP_RTC", "KD_RTC"); ok {
		cfg.RTC = b
	}
	if v := envFirst("KEIBIDROP_STUN", "KD_STUN"); v != "" {
		cfg.STUN = v
	}
	if b, ok := EnvBool("KEIBIDROP_COMPRESSION", "KD_COMPRESSION"); ok {
		cfg.Compression = b
	}
	if b, ok := EnvBool("KEIBIDROP_LOCAL", "KD_LOCAL"); ok {
		cfg.Local = b
	}
}

// envFirst returns the first non-empty value from the given environment variable names.
func envFirst(names ...string) string {
	for _, name := range names {
		if v := os.Getenv(name); v != "" {
			return v
		}
	}
	return ""
}

// EnvBool resolves a boolean env var from the given names; set=false means keep the current value.
// "0", "false", "no", "off" (any case) parse false, all else true, so NO_FUSE=false stays off.
// It is the one rule for a switch in the environment, in every program.
func EnvBool(names ...string) (val bool, set bool) {
	v := envFirst(names...)
	if v == "" {
		return false, false
	}
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "0", "false", "no", "off":
		return false, true
	default:
		return true, true
	}
}

// Warnings returns startup notes for redundant or tradeoff flag combinations; none are fatal.
// prefetch_on_open and live_collab act on different cache layers and compose cleanly.
func (c Config) Warnings() []string {
	var w []string
	if c.NoFUSE {
		if c.PrefetchOnOpen {
			w = append(w, "prefetch_on_open has no effect with no_fuse: it triggers on FUSE Open(), which never fires without a mount")
		}
		if c.LiveCollab {
			w = append(w, "live_collab has no effect with no_fuse: it tunes the FUSE mount cache, while no_fuse uses the AddFile/PullFile API")
		}
		if c.MountReadOnly {
			w = append(w, "mount_read_only has no effect with no_fuse: there is no mount; share_read_only is the enforced guarantee")
		}
	}
	if c.LiveCollab && runtime.GOOS == "darwin" {
		w = append(w, "live_collab enables macFUSE auto_cache: peers' same-size in-place edits become visible live, but files written via mmap on the mount (e.g. git's index) may be corrupted; do not run git operations on the mount in this mode")
	}
	return w
}
