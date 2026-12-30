// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: A program starts with the saved identity or not at all, and every
// ABOUTME: front end starts it the same way.

package common

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
	"github.com/stretchr/testify/require"
)

func TestStartIdentity_ASavedOneIsUsedOrTheStartFails(t *testing.T) {
	dir := t.TempDir()
	first := newTestKD(t)
	require.NoError(t, first.StartIdentity(dir, false, EnableOpts{}))
	second := newTestKD(t)
	require.NoError(t, second.StartIdentity(dir, false, EnableOpts{}))
	require.Equal(t, first.Identity.Fingerprint, second.Identity.Fingerprint)

	writeCorruptedIdentity(t, dir)
	onDisk := func() []byte {
		b, err := os.ReadFile(filepath.Join(dir, "identity.enc")) //nolint:gosec // a test's own file
		require.NoError(t, err)
		return b
	}
	damaged := onDisk()
	third := newTestKD(t)
	err := third.StartIdentity(dir, false, EnableOpts{})
	var unusable *UnusableIdentityError
	require.ErrorAs(t, err, &unusable)
	require.Equal(t, dir, unusable.Dir)
	require.ErrorContains(t, err, "KD_INCOGNITO=1")
	require.Equal(t, damaged, onDisk(), "nothing was replaced")
}

// With nothing saved there is nothing to lose: the program runs, and says that
// the code will not last.
func TestStartIdentity_ANewOneThatCannotBeMade(t *testing.T) {
	dir := t.TempDir()
	kd := newTestKD(t)
	var events []string
	kd.OnEvent = func(e string) { events = append(events, e) }
	noTerminal := func() (string, error) { return "", errors.New("no terminal") }
	require.NoError(t, kd.StartIdentity(dir, false, EnableOpts{PassphraseProtect: true, PassphraseProvider: noTerminal}))
	require.Nil(t, kd.Identity)
	require.False(t, identity.Saved(dir))
	require.Len(t, events, 1)
	require.True(t, strings.HasPrefix(events[0], "identity_error:"), events[0])
}

// A start with incognito set, and a toggle back that fails and one that works:
// the engine always reports the identity in use, and the toggle asks for the
// passphrase as the start would have.
func TestStartIdentity_IncognitoAndBack(t *testing.T) {
	dir := t.TempDir()
	passphrase := "wrong"
	opts := EnableOpts{PassphraseProtect: true, PassphraseProvider: func() (string, error) { return passphrase, nil }}
	saved := newTestKD(t)
	require.NoError(t, saved.StartIdentity(dir, false, EnableOpts{PassphraseProtect: true, PassphraseProvider: func() (string, error) { return "right", nil }}))

	kd := newTestKD(t)
	require.NoError(t, kd.StartIdentity(dir, true, opts))
	require.True(t, kd.Incognito)
	require.Nil(t, kd.Identity)
	temporary := kd.session.OwnFingerprint

	code, err := kd.ToggleIncognito(false, dir)
	require.Error(t, err)
	require.True(t, kd.Incognito, "the temporary code is still in use")
	require.Equal(t, temporary, code)

	passphrase = "right"
	code, err = kd.ToggleIncognito(false, dir)
	require.NoError(t, err)
	require.False(t, kd.Incognito)
	require.Equal(t, saved.Identity.Fingerprint, code)
}

func TestStartIdentity_AProtectedOneWithoutAPassphrase(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, newTestKD(t).StartIdentity(dir, false, EnableOpts{PassphraseProtect: true, PassphraseProvider: func() (string, error) { return "right", nil }}))
	err := newTestKD(t).StartIdentity(dir, false, EnableOpts{})
	require.ErrorIs(t, err, identity.ErrIdentityNeedsPassphrase)
}

// kd was fixed to stop on a saved identity that it cannot read, and the desktop
// app and kdmcp still went on under a temporary code: each had its own start.
func TestStartIdentity_IsTheOnlyWayInForAFrontEnd(t *testing.T) {
	for _, root := range []string{"../../../cmd", "../../../rustbridge"} {
		seen := 0
		require.NoError(t, filepath.WalkDir(root, func(path string, e os.DirEntry, err error) error {
			if err != nil || e.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			src, err := os.ReadFile(path) //nolint:gosec // this repository
			if err != nil {
				return err
			}
			require.NotContains(t, string(src), "EnablePersistentIdentity(", "%s: call StartIdentity", path)
			seen += strings.Count(string(src), ".StartIdentity(")
			return nil
		}))
		require.Positive(t, seen, root)
	}
}
