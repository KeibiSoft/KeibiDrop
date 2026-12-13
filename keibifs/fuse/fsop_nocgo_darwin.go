//go:build !cgo && darwin

// SPDX-License-Identifier: MIT

package fuse

import "syscall"

// ENOATTR is macOS's own error code.
const ENOATTR = int(syscall.ENOATTR)

// Options that control Setxattr operation (<sys/xattr.h> on macOS).
const (
	XATTR_CREATE  = 0x0002
	XATTR_REPLACE = 0x0004
)
