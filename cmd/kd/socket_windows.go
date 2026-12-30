// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build windows

package main

import "os"

// ensurePrivateDir creates dir. socketPath does not reach it on Windows, whose
// temp folder already belongs to the user.
func ensurePrivateDir(dir string) error { return os.MkdirAll(dir, 0o700) }
