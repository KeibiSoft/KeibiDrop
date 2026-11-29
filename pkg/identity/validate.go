// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
//
// ABOUTME: The one check a peer code passes before it is stored or dialed.
// ABOUTME: Its errors are sentences, because every surface shows them as they are.

package identity

import (
	"encoding/base64"
	"errors"
	"strings"
)

// CodeLength is the length of a peer code: 64 bytes of SHA-512 as base64url
// without padding (crypto.ProtocolFingerprintV0).
const CodeLength = 86

// codeBytes is the decoded length of a peer code.
const codeBytes = 64

// User-facing sentences, shown as they are by every surface.
//
//nolint:staticcheck // ST1005: user-facing sentences, shown as is.
var (
	ErrCodeEmpty = errors.New("The code is empty. Paste your friend's code or their invite link.")
	ErrCodeShape = errors.New("This is not a KeibiDrop code. A code has 86 letters, digits, - and _ and nothing else.")
)

// ValidateCode reports whether code is a peer code: trimmed, 86 base64url
// characters that strictly decode to 64 bytes. A code has no check digit, so
// most typos read as another device's code.
func ValidateCode(code string) error {
	code = strings.TrimSpace(code)
	if code == "" {
		return ErrCodeEmpty
	}
	if len(code) != CodeLength {
		return ErrCodeShape
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(code)
	if err != nil || len(raw) != codeBytes {
		return ErrCodeShape
	}
	return nil
}

// ShortCode returns the first eight characters of a code for a log line, or the
// whole string when it is shorter.
func ShortCode(code string) string {
	if len(code) > 8 {
		return code[:8]
	}
	return code
}
