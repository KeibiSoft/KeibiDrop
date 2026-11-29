// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package config

// The update check: keibidrop.com publishes the newest version in
// latest-version.txt, which the app reads once a day and on demand. The request
// carries nothing about this install.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// UpdateURL is where the newest released version is published: one line, the
// version number. Tests point it at a local server.
var UpdateURL = "https://keibidrop.com/latest-version.txt"

// UpdatePage is the page every notice can fall back to.
const UpdatePage = "https://keibidrop.com/install.html"

// updateDownloadBase is where the release files live, followed by the version
// tag and the file name.
const updateDownloadBase = "https://github.com/KeibiSoft/KeibiDrop/releases/download/"

// UpdateCheckEvery is how often the app asks by itself. A check on demand
// ignores it.
const UpdateCheckEvery = 24 * time.Hour

// updateTimeout bounds one request. The callers run the check off the UI
// thread.
const updateTimeout = 5 * time.Second

// Install channels, told from the path of the running executable. A channel
// that downloads gets Download; one that a package manager owns gets Hint.
const (
	ChannelDMG        = "dmg"        // the macOS app bundle, from the DMG
	ChannelInstaller  = "installer"  // the Windows installer, by hand or through winget
	ChannelZip        = "zip"        // the Windows zip, unpacked by hand
	ChannelDeb        = "deb"        // the .deb installed by hand, from the download page
	ChannelApt        = "apt"        // the .deb from the apt repository (a keibisoft source is configured)
	ChannelTar        = "tar"        // a tarball unpacked by hand, or a development build
	ChannelHomebrew   = "homebrew"   // brew install keibidrop
	ChannelSnap       = "snap"       // snap install keibidrop
	ChannelChocolatey = "chocolatey" // choco install keibidrop
	ChannelWinget     = "winget"     // the portable winget package (0.5.x)
)

// ErrNotAVersion is returned when the published file does not hold a version
// number, so a captive portal's HTML page is never shown as an update.
var ErrNotAVersion = errors.New("latest-version.txt does not hold a version number")

// publishedVersion is what latest-version.txt may hold: MAJOR.MINOR.PATCH, a
// leading v, and at most a short suffix such as -rc1. The string goes into the
// download address, so nothing else passes.
var publishedVersion = regexp.MustCompile(`^v?[0-9]{1,9}\.[0-9]{1,9}\.[0-9]{1,9}(-[0-9A-Za-z]{1,16})?$`)

// UpdateInfo is one answer of the check.
type UpdateInfo struct {
	Current string `json:"current"`
	Latest  string `json:"latest"`
	// Newer is true when Latest is a newer release than Current.
	Newer   bool   `json:"newer"`
	Channel string `json:"channel"`
	// Download is the release file for this platform when the channel is a
	// download (DMG, installer, zip, .deb, tarball). Empty for the others.
	Download string `json:"download_url,omitempty"`
	// Hint is the one-line upgrade command when a package manager owns the
	// install (Homebrew, the apt repository, snap, Chocolatey, winget). Empty
	// for the others.
	Hint string `json:"hint,omitempty"`
	// Page is the install page, for every channel.
	Page      string    `json:"page"`
	CheckedAt time.Time `json:"checked_at"`
	// Cached is true when the answer came from the daily stamp, not the site.
	Cached bool `json:"cached"`
}

// CheckUpdate asks the site for the newest version and says what this build
// should do. An unreachable site, a non-200 answer or a body that is not a
// version is an error, and the caller shows nothing.
func CheckUpdate(ctx context.Context, current string) (UpdateInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, updateTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, UpdateURL, nil)
	if err != nil {
		return UpdateInfo{}, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return UpdateInfo{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return UpdateInfo{}, fmt.Errorf("latest-version.txt: HTTP %d", resp.StatusCode)
	}
	buf, err := io.ReadAll(io.LimitReader(resp.Body, 64))
	if err != nil {
		return UpdateInfo{}, err
	}
	latest := strings.TrimSpace(string(buf))
	if !publishedVersion.MatchString(latest) {
		return UpdateInfo{}, ErrNotAVersion
	}
	return DescribeUpdate(current, latest, InstallChannel(), runtime.GOOS, runtime.GOARCH, time.Now()), nil
}

// CheckUpdateCached is CheckUpdate once a day: it answers from the stamp in the
// config folder while it is younger than UpdateCheckEvery, else asks the site
// and writes the stamp. force asks at once.
func CheckUpdateCached(ctx context.Context, current string, force bool) (UpdateInfo, error) {
	if !force {
		if st, ok := readUpdateStamp(); ok && time.Since(st.CheckedAt) < UpdateCheckEvery {
			info := DescribeUpdate(current, st.Latest, InstallChannel(), runtime.GOOS, runtime.GOARCH, st.CheckedAt)
			info.Cached = true
			return info, nil
		}
	}
	info, err := CheckUpdate(ctx, current)
	if err != nil {
		return UpdateInfo{}, err
	}
	writeUpdateStamp(updateStamp{CheckedAt: info.CheckedAt, Latest: info.Latest})
	return info, nil
}

// DescribeUpdate fills an UpdateInfo from the two versions and the install
// facts. It is the pure part of the check, so every platform's answer is
// testable from one machine.
func DescribeUpdate(current, latest, channel, goos, goarch string, at time.Time) UpdateInfo {
	info := UpdateInfo{
		Current:   current,
		Latest:    latest,
		Newer:     NewerVersion(current, latest),
		Channel:   channel,
		Page:      UpdatePage,
		CheckedAt: at,
	}
	if !info.Newer {
		return info
	}
	info.Download = DownloadURL(latest, goos, goarch, channel)
	info.Hint = UpgradeHint(channel)
	return info
}

// NewerVersion is true when latest is a newer MAJOR.MINOR.PATCH than current,
// ignoring a leading v and anything after a dash, plus, space or parenthesis. A
// string that is not a version is never newer.
func NewerVersion(current, latest string) bool {
	cur := versionParts(current)
	lat := versionParts(latest)
	if cur == nil || lat == nil {
		return false
	}
	for i := range 3 {
		if lat[i] != cur[i] {
			return lat[i] > cur[i]
		}
	}
	return false
}

func versionParts(v string) []int {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if i := strings.IndexAny(v, "-+ ("); i >= 0 {
		v = v[:i]
	}
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return nil
	}
	out := make([]int, 3)
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return nil
		}
		out[i] = n
	}
	return out
}

// InstallChannel tells how this build was installed, from the path of the
// running executable (symbolic links resolved) and the snap environment.
func InstallChannel() string {
	exe, err := os.Executable()
	if err == nil {
		if real, err := filepath.EvalSymlinks(exe); err == nil {
			exe = real
		}
	}
	return channelFor(runtime.GOOS, exe, os.Getenv("SNAP"), aptRepoConfigured())
}

// aptRepoConfigured is true when an apt source for KeibiSoft's repository is
// on this machine, which tells an apt install from a .deb installed by hand:
// both put the same files in the same places.
func aptRepoConfigured() bool {
	for _, pat := range []string{"/etc/apt/sources.list.d/*keibi*", "/etc/apt/sources.list.d/*keibisoft*"} {
		if m, _ := filepath.Glob(pat); len(m) > 0 {
			return true
		}
	}
	return false
}

// channelFor is InstallChannel without the process: the OS, the executable
// path, SNAP, and whether an apt source exists. Backslashes read as slashes on
// every platform.
func channelFor(goos, exe, snapEnv string, aptRepo bool) string {
	p := strings.ToLower(strings.ReplaceAll(exe, "\\", "/"))
	switch goos {
	case "darwin":
		switch {
		case strings.Contains(p, "/cellar/") || strings.Contains(p, "/homebrew/"):
			return ChannelHomebrew
		case strings.Contains(p, ".app/contents/macos/"):
			return ChannelDMG
		}
		return ChannelTar
	case "windows":
		switch {
		case strings.Contains(p, "/chocolatey/lib/"):
			return ChannelChocolatey
		case strings.Contains(p, "/winget/packages/"):
			return ChannelWinget
		case strings.Contains(p, "/program files/keibidrop/"):
			return ChannelInstaller
		}
		return ChannelZip
	default:
		switch {
		case snapEnv != "" || strings.HasPrefix(p, "/snap/"):
			return ChannelSnap
		case strings.Contains(p, "/linuxbrew/") || strings.Contains(p, "/cellar/"):
			return ChannelHomebrew
		case strings.HasPrefix(p, "/usr/local/bin/"):
			// nfpm.yaml puts the .deb and .rpm files here, from the download
			// page or from the apt repository.
			if aptRepo {
				return ChannelApt
			}
			return ChannelDeb
		}
		return ChannelTar
	}
}

// DownloadURL is the release file for a version on a platform, or "" for a
// package manager's channel. The names are the ones release.yml publishes.
func DownloadURL(version, goos, goarch, channel string) string {
	version = strings.TrimPrefix(strings.TrimSpace(version), "v")
	base := updateDownloadBase + "v" + version + "/"
	switch channel {
	case ChannelDMG:
		return base + "keibidrop-" + version + "-darwin-" + goarch + ".dmg"
	case ChannelInstaller:
		return base + "keibidrop-" + version + "-windows-" + goarch + "-setup.exe"
	case ChannelZip:
		return base + "keibidrop-" + version + "-windows-" + goarch + ".zip"
	case ChannelDeb:
		return base + "keibidrop_" + version + "_" + goarch + ".deb"
	case ChannelTar:
		return base + "keibidrop-" + version + "-" + goos + "-" + goarch + ".tar.gz"
	}
	return ""
}

// UpgradeHint is the one line to run when a package manager owns the install,
// or "" when the channel downloads.
func UpgradeHint(channel string) string {
	switch channel {
	case ChannelHomebrew:
		return "brew upgrade keibidrop"
	case ChannelApt:
		return "sudo apt update && sudo apt install --only-upgrade keibidrop"
	case ChannelSnap:
		return "sudo snap refresh keibidrop"
	case ChannelChocolatey:
		return "choco upgrade keibidrop"
	case ChannelWinget:
		return "winget upgrade KeibiSoft.KeibiDrop"
	}
	return ""
}

// updateStamp is the last check, kept in the config directory so the daily
// cadence survives a restart and a start inside the day shows the notice
// without asking the site.
type updateStamp struct {
	CheckedAt time.Time `json:"checked_at"`
	Latest    string    `json:"latest"`
}

func updateStampPath() string { return filepath.Join(ConfigDir(), "update-check.json") }

func readUpdateStamp() (updateStamp, bool) {
	var st updateStamp
	b, err := os.ReadFile(updateStampPath())
	if err != nil || json.Unmarshal(b, &st) != nil || st.CheckedAt.IsZero() || !publishedVersion.MatchString(st.Latest) {
		return updateStamp{}, false
	}
	return st, true
}

// writeUpdateStamp is best effort: a read-only config directory costs one
// extra request a day, nothing else.
func writeUpdateStamp(st updateStamp) {
	b, err := json.Marshal(st)
	if err != nil {
		return
	}
	if err := os.MkdirAll(ConfigDir(), 0o755); err != nil {
		return
	}
	_ = os.WriteFile(updateStampPath(), b, 0o644)
}
