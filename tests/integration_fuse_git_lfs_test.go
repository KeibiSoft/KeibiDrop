// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: A git repository with LFS files works across two mounts: it is made
// ABOUTME: on one, cloned and changed through the other, and both sides agree.

package tests

import (
	"bytes"
	"crypto/rand"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestFUSEtoFUSE_GitLFS(t *testing.T) {
	skipIfNoFUSE(t)
	if _, err := exec.LookPath("git-lfs"); err != nil {
		t.Skip("git-lfs is not installed")
	}
	p := connectFUSEPeers(t, false)

	home := t.TempDir()
	run := func(dir string, args ...string) (string, error) {
		c := exec.Command("git", args...) //#nosec G204 -- fixed test commands
		c.Dir = dir
		c.Env = append(os.Environ(), "HOME="+home, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
		out, err := c.CombinedOutput()
		return string(out), err
	}
	git := func(dir string, args ...string) string {
		t.Helper()
		out, err := run(dir, args...)
		require.NoError(t, err, "git %v: %s", args, out)
		return out
	}
	git(home, "config", "--global", "user.email", "test@example.com")
	git(home, "config", "--global", "user.name", "test")
	git(home, "lfs", "install")

	aliceRepo := filepath.Join(p.aliceMount, "repo")
	bobRepo := filepath.Join(p.bobMount, "repo")
	require.NoError(t, os.Mkdir(aliceRepo, 0o750))
	git(aliceRepo, "init", "-q", "-b", "main")
	git(aliceRepo, "lfs", "track", "*.bin")
	want := map[string][]byte{"a.bin": make([]byte, 1<<20), "b.bin": make([]byte, 7<<20+13), "c.bin": make([]byte, 24<<20)}
	for name, data := range want {
		_, err := rand.Read(data)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(aliceRepo, name), data, 0o600))
	}
	git(aliceRepo, "add", "-A")
	git(aliceRepo, "commit", "-q", "-m", "one")

	WaitForFileOnMount(t, filepath.Join(bobRepo, "c.bin"), 30*time.Second)
	require.Eventually(t, func() bool { return len(diffTrees(t, aliceRepo, bobRepo)) == 0 },
		60*time.Second, time.Second, "the repository differs between the mounts")
	git(bobRepo, "lfs", "fsck")
	require.Empty(t, git(bobRepo, "status", "--porcelain"))

	// The clone takes the LFS objects through bob's mount.
	clone := filepath.Join(t.TempDir(), "clone")
	git(home, "clone", "-q", "file://"+bobRepo, clone)
	for name, data := range want {
		got, err := os.ReadFile(filepath.Join(clone, name)) //#nosec G304 -- test paths
		require.NoError(t, err)
		require.True(t, bytes.Equal(data, got), "%s differs in the clone", name)
	}

	// bob changes an LFS file and commits; alice gets the commit and the bytes.
	copy(want["b.bin"][1000:], "changed on the other side")
	require.NoError(t, os.WriteFile(filepath.Join(bobRepo, "b.bin"), want["b.bin"], 0o600))
	git(bobRepo, "add", "-A")
	git(bobRepo, "commit", "-q", "-m", "two")
	head := git(bobRepo, "rev-parse", "HEAD")
	require.Eventually(t, func() bool {
		got, err := os.ReadFile(filepath.Join(aliceRepo, "b.bin")) //#nosec G304 -- test paths
		at, gitErr := run(aliceRepo, "rev-parse", "HEAD")
		return err == nil && gitErr == nil && at == head && bytes.Equal(got, want["b.bin"])
	}, 60*time.Second, time.Second, "alice does not see bob's commit")
	git(aliceRepo, "lfs", "fsck")
	git(aliceRepo, "fsck", "--full")
}
