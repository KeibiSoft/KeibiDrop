// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
//
// ABOUTME: The update check: a newer published version is an offer with the download
// ABOUTME: for the platform or the package manager's line, junk and errors are nothing,
// ABOUTME: and the daily stamp keeps the app from asking the site more than once a day.

package config

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/stretchr/testify/require"
)

// serveVersion is a site that answers latest-version.txt with body and counts
// the requests. It points UpdateURL at itself for the test's life.
func serveVersion(t *testing.T, status int, body string) *atomic.Int32 {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	old := UpdateURL
	UpdateURL = srv.URL + "/latest-version.txt"
	t.Cleanup(func() { UpdateURL = old })
	return &hits
}

func TestCheckUpdate_ANewerVersionIsAnOffer(t *testing.T) {
	serveVersion(t, http.StatusOK, "9.9.9\n")
	info, err := CheckUpdate(context.Background(), "0.5.1 (abc1234)")
	require.NoError(t, err)
	require.True(t, info.Newer)
	require.Equal(t, "9.9.9", info.Latest)
	require.Equal(t, "0.5.1 (abc1234)", info.Current)
	require.Equal(t, UpdatePage, info.Page)
	require.NotEmpty(t, info.Channel)
	require.True(t, info.Download != "" || info.Hint != "", "an offer names a download or a command")
	require.False(t, info.CheckedAt.IsZero())
	require.False(t, info.Cached)
}

func TestCheckUpdate_TheSameOrAnOlderVersionIsNothing(t *testing.T) {
	for _, published := range []string{"0.5.1", "0.4.8", "v0.5.1"} {
		serveVersion(t, http.StatusOK, published)
		info, err := CheckUpdate(context.Background(), "0.5.1")
		require.NoError(t, err, published)
		require.False(t, info.Newer, published)
		require.Empty(t, info.Download, published)
		require.Empty(t, info.Hint, published)
	}
}

func TestCheckUpdate_JunkAndErrorsAreErrors(t *testing.T) {
	serveVersion(t, http.StatusOK, "<html><title>Sign in to the network</title></html>")
	_, err := CheckUpdate(context.Background(), "0.5.1")
	require.ErrorIs(t, err, ErrNotAVersion)

	serveVersion(t, http.StatusNotFound, "not here")
	_, err = CheckUpdate(context.Background(), "0.5.1")
	require.Error(t, err)

	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close() // a site that does not answer
	old := UpdateURL
	UpdateURL = srv.URL
	t.Cleanup(func() { UpdateURL = old })
	_, err = CheckUpdate(context.Background(), "0.5.1")
	require.Error(t, err)
}

// The published version goes into the download address, so the file must hold
// a version and nothing else: a suffix past a space or a plus, a path or a
// fragment is refused, from the site and from the stamp read back.
func TestCheckUpdate_OnlyAPlainVersionIsAnOffer(t *testing.T) {
	for _, published := range []string{"9.9.9", "v9.9.9", "9.9.9-rc1"} {
		serveVersion(t, http.StatusOK, published)
		info, err := CheckUpdate(context.Background(), "0.5.1")
		require.NoError(t, err, published)
		require.True(t, info.Newer, published)
	}
	for _, published := range []string{
		"9.9.9/../../../../evil/repo/releases/download/x#",
		"9.9.9-../x", "9.9.9 (abc)", "9.9.9+build", "9.9.9-a/b", "9.9.9-averyveryverylongsuffix",
	} {
		serveVersion(t, http.StatusOK, published)
		_, err := CheckUpdate(context.Background(), "0.5.1")
		require.ErrorIs(t, err, ErrNotAVersion, published)
	}

	dir := t.TempDir()
	t.Setenv("KEIBIDROP_CONFIG_DIR", dir)
	bad, _ := json.Marshal(updateStamp{CheckedAt: time.Now(), Latest: "9.9.9-../x"})
	require.NoError(t, os.WriteFile(filepath.Join(dir, "update-check.json"), bad, 0o644))
	_, ok := readUpdateStamp()
	require.False(t, ok, "a stamp with a changed version is no stamp")
}

func TestNewerVersion_ReadsReleasesAndRefusesTheRest(t *testing.T) {
	type versionCase struct {
		current, latest string
		newer           bool
	}
	cases := []versionCase{
		{"0.5.1", "0.6.0", true},
		{"0.5.1", "0.5.2", true},
		{"0.5.1", "1.0.0", true},
		{"0.5.1", "0.5.1", false},
		{"0.6.0", "0.5.9", false},
		{"0.5.1 (abc1234)", "0.6.0", true}, // KD_GetVersion's form
		{"v0.5.1", "v0.6.0", true},
		{"0.6.0-rc1", "0.6.0", false}, // the suffix is ignored, same release
		{"0.5.10", "0.5.9", false},    // numeric, not lexical
		{"dev", "0.6.0", false},       // a development build is never told to update
		{"0.5.1", "latest", false},    // junk is never an update
		{"0.5.1", "0.6", false},
		{"0.5.1", "", false},
	}
	testkit.RunTable(t, cases, func(c versionCase) string { return c.current + " to " + c.latest },
		func(t *testing.T, c versionCase) error {
			require.Equal(t, c.newer, NewerVersion(c.current, c.latest), "%q -> %q", c.current, c.latest)
			return nil
		})
}

func TestChannelFor_TellsTheInstallFromThePath(t *testing.T) {
	type channelCase struct {
		goos, exe, snap string
		aptRepo         bool
		want            string
	}
	cases := []channelCase{
		{"darwin", "/Applications/KeibiDrop.app/Contents/MacOS/keibidrop", "", false, ChannelDMG},
		{"darwin", "/Users/me/Downloads/KeibiDrop.app/Contents/MacOS/keibidrop", "", false, ChannelDMG},
		{"darwin", "/opt/homebrew/Cellar/keibidrop/0.5.1/bin/keibidrop", "", false, ChannelHomebrew},
		{"darwin", "/usr/local/Cellar/keibidrop/0.5.1/bin/keibidrop", "", false, ChannelHomebrew},
		{"darwin", "/Users/me/work/KeibiDrop/rust/target/release/keibidrop-rust", "", false, ChannelTar},
		{"windows", `C:\Program Files\KeibiDrop\keibidrop.exe`, "", false, ChannelInstaller},
		{"windows", `C:\ProgramData\chocolatey\lib\keibidrop\tools\keibidrop.exe`, "", false, ChannelChocolatey},
		{"windows", `C:\Users\me\AppData\Local\Microsoft\WinGet\Packages\KeibiSoft.KeibiDrop_x\keibidrop.exe`, "", false, ChannelWinget},
		{"windows", `C:\Users\me\Downloads\keibidrop-0.5.1-windows-amd64\keibidrop.exe`, "", false, ChannelZip},
		{"linux", "/usr/local/bin/keibidrop", "", false, ChannelDeb},
		{"linux", "/usr/local/bin/keibidrop", "", true, ChannelApt},
		{"linux", "/snap/keibidrop/2/bin/keibidrop", "/snap/keibidrop/2", false, ChannelSnap},
		{"linux", "/snap/keibidrop/2/bin/keibidrop", "", false, ChannelSnap},
		{"linux", "/home/linuxbrew/.linuxbrew/Cellar/keibidrop/0.5.1/bin/keibidrop", "", false, ChannelHomebrew},
		{"linux", "/home/me/keibidrop-0.5.1-linux-amd64/keibidrop", "", false, ChannelTar},
	}
	testkit.RunTable(t, cases, func(c channelCase) string { return c.goos + " " + c.exe },
		func(t *testing.T, c channelCase) error {
			require.Equal(t, c.want, channelFor(c.goos, c.exe, c.snap, c.aptRepo), "%s %s", c.goos, c.exe)
			return nil
		})
}

func TestDownloadURL_NamesTheReleaseFiles(t *testing.T) {
	const base = "https://github.com/KeibiSoft/KeibiDrop/releases/download/v0.6.0/"
	type urlCase struct {
		goos, goarch, channel, want string
	}
	cases := []urlCase{
		{"darwin", "arm64", ChannelDMG, base + "keibidrop-0.6.0-darwin-arm64.dmg"},
		{"darwin", "amd64", ChannelDMG, base + "keibidrop-0.6.0-darwin-amd64.dmg"},
		{"windows", "amd64", ChannelInstaller, base + "keibidrop-0.6.0-windows-amd64-setup.exe"},
		{"windows", "amd64", ChannelZip, base + "keibidrop-0.6.0-windows-amd64.zip"},
		{"linux", "amd64", ChannelDeb, base + "keibidrop_0.6.0_amd64.deb"},
		{"linux", "amd64", ChannelApt, ""},
		{"linux", "amd64", ChannelTar, base + "keibidrop-0.6.0-linux-amd64.tar.gz"},
		{"darwin", "arm64", ChannelHomebrew, ""},
		{"linux", "amd64", ChannelSnap, ""},
		{"windows", "amd64", ChannelChocolatey, ""},
		{"windows", "amd64", ChannelWinget, ""},
	}
	testkit.RunTable(t, cases, func(c urlCase) string { return c.goos + " " + c.goarch + " " + c.channel },
		func(t *testing.T, c urlCase) error {
			require.Equal(t, c.want, DownloadURL("v0.6.0", c.goos, c.goarch, c.channel), c.channel)
			return nil
		})
}

func TestDescribeUpdate_OneOfferPerChannel(t *testing.T) {
	channels := []string{ChannelDMG, ChannelInstaller, ChannelZip, ChannelDeb, ChannelTar,
		ChannelApt, ChannelHomebrew, ChannelSnap, ChannelChocolatey, ChannelWinget}
	for _, ch := range channels {
		info := DescribeUpdate("0.5.1", "0.6.0", ch, "linux", "amd64", time.Now())
		require.True(t, info.Newer, ch)
		require.Equal(t, UpdatePage, info.Page, ch)
		require.True(t, (info.Download != "") != (info.Hint != ""), "%s: a download or a command, never both or neither", ch)
	}
	for _, ch := range []string{ChannelHomebrew, ChannelApt, ChannelSnap, ChannelChocolatey, ChannelWinget} {
		require.NotEmpty(t, UpgradeHint(ch), ch)
	}
	// Nothing is offered when the build is current, whatever the channel.
	info := DescribeUpdate("0.6.0", "0.6.0", ChannelDMG, "darwin", "arm64", time.Now())
	require.False(t, info.Newer)
	require.Empty(t, info.Download)
	require.Empty(t, info.Hint)
}

func TestCheckUpdateCached_AsksTheSiteOnceADay(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KEIBIDROP_CONFIG_DIR", dir)
	hits := serveVersion(t, http.StatusOK, "9.9.9")

	first, err := CheckUpdateCached(context.Background(), "0.5.1", false)
	require.NoError(t, err)
	require.True(t, first.Newer)
	require.False(t, first.Cached)
	require.EqualValues(t, 1, hits.Load())
	require.FileExists(t, filepath.Join(dir, "update-check.json"))

	// Inside the day: the stamp answers, the site is not asked.
	again, err := CheckUpdateCached(context.Background(), "0.5.1", false)
	require.NoError(t, err)
	require.True(t, again.Newer)
	require.True(t, again.Cached)
	require.Equal(t, "9.9.9", again.Latest)
	require.EqualValues(t, 1, hits.Load())

	// On demand: the site is asked.
	forced, err := CheckUpdateCached(context.Background(), "0.5.1", true)
	require.NoError(t, err)
	require.False(t, forced.Cached)
	require.EqualValues(t, 2, hits.Load())

	// A stamp older than a day is stale: the site is asked again.
	stale, _ := json.Marshal(updateStamp{CheckedAt: time.Now().Add(-25 * time.Hour), Latest: "9.9.9"})
	require.NoError(t, os.WriteFile(filepath.Join(dir, "update-check.json"), stale, 0o644))
	_, err = CheckUpdateCached(context.Background(), "0.5.1", false)
	require.NoError(t, err)
	require.EqualValues(t, 3, hits.Load())

	// A broken stamp is no stamp.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "update-check.json"), []byte("{"), 0o644))
	_, err = CheckUpdateCached(context.Background(), "0.5.1", false)
	require.NoError(t, err)
	require.EqualValues(t, 4, hits.Load())
}

func TestCheckUpdateCached_ASiteErrorLeavesTheStampAlone(t *testing.T) {
	t.Setenv("KEIBIDROP_CONFIG_DIR", t.TempDir())
	serveVersion(t, http.StatusServiceUnavailable, "")
	_, err := CheckUpdateCached(context.Background(), "0.5.1", false)
	require.Error(t, err)
	_, ok := readUpdateStamp()
	require.False(t, ok, "a failed check must not stamp the day")
}

// TestCheckUpdate_Live asks the real site. Set KD_LIVE_UPDATE_CHECK=1 to run
// it. It proves the published file is read as a version and that an old build
// is told to update.
func TestCheckUpdate_Live(t *testing.T) {
	if os.Getenv("KD_LIVE_UPDATE_CHECK") == "" {
		t.Skip("set KD_LIVE_UPDATE_CHECK=1 to ask keibidrop.com")
	}
	info, err := CheckUpdate(context.Background(), "0.0.1")
	require.NoError(t, err)
	require.NotNil(t, versionParts(info.Latest), "the site published %q", info.Latest)
	require.True(t, info.Newer, "0.0.1 must be older than the published %s", info.Latest)
	require.True(t, info.Download != "" || info.Hint != "")
	b, _ := json.MarshalIndent(info, "", "  ")
	t.Logf("live answer for a 0.0.1 build:\n%s", b)
}
