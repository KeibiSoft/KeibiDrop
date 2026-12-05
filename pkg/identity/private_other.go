// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !windows

package identity

import "os"

// restrictToOwner has nothing to do here: the mode bits make the file private.
func restrictToOwner(string, os.FileMode) error { return nil }
