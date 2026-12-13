// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
// ABOUTME: A pull finds a shared file under either spelling of its name (with or
// ABOUTME: without the share-root slash), and a name the friend does not share is ErrNotFound.

package common

import (
	"bytes"
	"errors"
	"syscall"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	synctracker "github.com/KeibiSoft/KeibiDrop/pkg/sync-tracker"
	"github.com/stretchr/testify/require"
)

// A Teleport share lists "/a.bin", a no-FUSE share "b.bin". The pull finds
// either file under both spellings.
func TestPullFile_FindsASharedFileUnderEitherSpelling(t *testing.T) {
	data := bytes.Repeat([]byte("keibidrop-abc-"), 40000)
	type spellingCase struct{ listed, asked string }
	cases := []spellingCase{
		{"/a.bin", "a.bin"},
		{"b.bin", "/b.bin"},
		{"c.bin", "c.bin"},
	}
	testkit.RunTable(t, cases, func(c spellingCase) string { return c.listed + " asked as " + c.asked },
		func(t *testing.T, c spellingCase) error {
			cli := &servingCli{data: data}
			kd, _, _ := newPullTestKD(t, cli, c.listed, len(data))
			dst := t.TempDir() + "/out.bin"
			require.NoError(t, kd.PullFile(c.asked, dst), "listed %q, asked %q", c.listed, c.asked)
			requireFileEquals(t, dst, data)
			kd.SyncTracker.LocalFilesMu.RLock()
			_, tracked := kd.SyncTracker.LocalFiles[c.listed]
			kd.SyncTracker.LocalFilesMu.RUnlock()
			require.True(t, tracked, "the saved file is tracked under the friend's spelling %q", c.listed)
			return nil
		})
}

func TestPullFile_UnsharedNameIsErrNotFound(t *testing.T) {
	kd, _, _ := newPullTestKD(t, &servingCli{data: []byte("x")}, "shared.bin", 1)
	kd.SyncTracker.RemoteFiles = map[string]*synctracker.File{"shared.bin": {RelativePath: "shared.bin", Size: 1}}
	err := kd.PullFile("other.bin", t.TempDir()+"/other.bin")
	require.Error(t, err)
	require.True(t, errors.Is(err, ErrNotFound), "error %v is not ErrNotFound", err)
	require.True(t, errors.Is(err, syscall.ENOENT), "error %v lost ENOENT, which library callers check", err)
	require.Contains(t, err.Error(), `"other.bin"`)
}
