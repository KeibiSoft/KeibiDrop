// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
//
// ABOUTME: On Windows a private file mode becomes a protected ACL for this
// ABOUTME: user, SYSTEM and the Administrators; Windows ignores mode bits.

//go:build windows

package identity

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// restrictToOwner gives a file with a private mode an ACL for this user, SYSTEM
// and Administrators only, without inheritance: Windows ignores mode bits. A
// file system without ACLs (FAT) has nothing to restrict.
func restrictToOwner(path string, mode os.FileMode) error {
	if mode&0o077 != 0 {
		return nil
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return fmt.Errorf("private file %q: current user: %w", path, err)
	}
	sd, err := windows.SecurityDescriptorFromString(
		"D:P(A;;FA;;;" + user.User.Sid.String() + ")(A;;FA;;;SY)(A;;FA;;;BA)")
	if err != nil {
		return fmt.Errorf("private file %q: %w", path, err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return fmt.Errorf("private file %q: %w", path, err)
	}
	err = windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, dacl, nil)
	if errors.Is(err, windows.ERROR_NOT_SUPPORTED) || errors.Is(err, windows.ERROR_INVALID_FUNCTION) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("private file %q: set ACL: %w", path, err)
	}
	return nil
}
