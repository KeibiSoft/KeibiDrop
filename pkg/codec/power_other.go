// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

//go:build !(darwin && !ios) && !(linux && !android) && !windows

package codec

// readPower has no reader here: mobile reports power through its bindings, and
// a browser tab does not encode. Mains, the full budget.
func readPower() Power { return PowerMains }
