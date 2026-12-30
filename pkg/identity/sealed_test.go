// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package identity

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// A sealed file round-trips under its label, refuses another label and another
// master key, reports a missing file as not-exist, and a rewrite replaces it.
func TestSealedFileRoundTrip(t *testing.T) {
	dir := t.TempDir()
	src := newTestMasterKeySource(t)

	_, err := ReadSealedFile(dir, "notes.enc", "keibidrop-notes-file-v1", src)
	require.True(t, os.IsNotExist(err), "a missing file is reported as not-exist, got %v", err)

	require.NoError(t, WriteSealedFile(dir, "notes.enc", "keibidrop-notes-file-v1", src, []byte(`{"n":1}`)))
	raw, err := os.ReadFile(filepath.Join(dir, "notes.enc"))
	require.NoError(t, err)
	require.True(t, IsV1Envelope(raw), "the file is a KDID envelope")
	require.NotContains(t, string(raw), `"n":1`, "the plaintext is not on disk")

	got, err := ReadSealedFile(dir, "notes.enc", "keibidrop-notes-file-v1", src)
	require.NoError(t, err)
	require.Equal(t, `{"n":1}`, string(got))

	_, err = ReadSealedFile(dir, "notes.enc", "keibidrop-other-file-v1", src)
	require.Error(t, err, "another label does not open the file")

	other := &stubMasterKeySource{key: []byte("another-master-key-32-bytes-ok!!")}
	_, err = ReadSealedFile(dir, "notes.enc", "keibidrop-notes-file-v1", other)
	require.Error(t, err, "another master key does not open the file")

	require.NoError(t, WriteSealedFile(dir, "notes.enc", "keibidrop-notes-file-v1", src, []byte(`{"n":2}`)))
	got, err = ReadSealedFile(dir, "notes.enc", "keibidrop-notes-file-v1", src)
	require.NoError(t, err)
	require.Equal(t, `{"n":2}`, string(got))
}
