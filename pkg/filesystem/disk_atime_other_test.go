// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !windows

package filesystem

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// diskAtime returns the access time that the disk keeps for path.
func diskAtime(t *testing.T, path string) time.Time {
	t.Helper()
	st, err := platLstat(path)
	require.NoError(t, err)
	return st.Atim.Time()
}
