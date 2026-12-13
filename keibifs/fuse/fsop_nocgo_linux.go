//go:build !cgo && linux

// SPDX-License-Identifier: MIT

package fuse

// Linux has no ENOATTR: fsop_cgo.go defines it as ENODATA, as Linux does.
const ENOATTR = ENODATA

// Options that control Setxattr operation (<sys/xattr.h> on Linux).
const (
	XATTR_CREATE  = 1
	XATTR_REPLACE = 2
)
