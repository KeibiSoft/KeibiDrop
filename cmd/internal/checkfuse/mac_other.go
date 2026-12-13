// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !darwin

package checkfuse

// macBackend: macOS only (mac_darwin.go).
func macBackend() (bool, string) { return false, "" }
