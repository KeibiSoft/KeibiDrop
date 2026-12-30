// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

// noteCaseClash reports a name that stayed out of the mount: it differs from an
// entry only by case, on a save folder that ignores case. The app can tell the
// person which name is missing and why.
func (kd *KeibiDrop) noteCaseClash(path, _ string) {
	kd.emitEvent("case_clash:" + path)
}
