// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.
// ABOUTME: Guards the Save button after an interrupted download: a full-size file with no chunk map
// ABOUTME: and wrong bytes (a pull killed before its first sidecar) must not be reported as saved.

package mobile

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestSaveFile_FullSizeFileWithoutSidecarIsNotReportedSaved builds what a pull
// leaves when the app dies before the first .kdbitmap write: full size, the
// first chunk only, no sidecar. SaveFile must not report it saved.
func TestSaveFile_FullSizeFileWithoutSidecarIsNotReportedSaved(t *testing.T) {
	const size = 8 << 20
	// A real engine with no session (newSaveFileAPI): a SaveFile that pulls
	// fails at once with ErrInvalidSession instead of reaching a bare engine.
	api, dst := newSaveFileAPI(t, "big.bin", size)

	partial := make([]byte, size) // pre-allocated, zeros after the first chunk
	for i := 0; i < 4<<20; i++ {
		partial[i] = byte(i%251 + 1)
	}
	require.NoError(t, os.WriteFile(dst, partial, 0o644))

	path, err := api.SaveFile("big.bin")
	require.Error(t, err, "SaveFile reported %q as saved: a full-size file with no chunk map and incomplete bytes", path)
}
