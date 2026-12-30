// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: How a program takes on this device's identity at its start. Every
// ABOUTME: front end goes through StartIdentity, so all treat a saved one alike.

package common

import (
	"fmt"

	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
)

// UnusableIdentityError says that this device has a saved identity and that it
// cannot be used. The program must stop: one that goes on has a temporary code
// and no contacts, and its friends cannot find it.
type UnusableIdentityError struct {
	Dir   string
	Cause error
}

// Error is for a terminal. The desktop app words Cause itself.
func (e *UnusableIdentityError) Error() string {
	return fmt.Sprintf("the identity saved in %s cannot be used: %v. Nothing in the folder was replaced. "+
		"Fix the cause and start again, or set KD_INCOGNITO=1 to start with a temporary code and no contacts", e.Dir, e.Cause)
}

func (e *UnusableIdentityError) Unwrap() error { return e.Cause }

// StartIdentity gives the program the identity of this device, made on the first
// start, or leaves it the temporary code when incognito is set. A saved identity
// that cannot be used is an *UnusableIdentityError. With nothing saved there is
// nothing to lose, so a new identity that cannot be saved is an identity_error
// event, and the program goes on with the temporary code.
func (kd *KeibiDrop) StartIdentity(configDir string, incognito bool, opts EnableOpts) error {
	kd.identityOpts = opts // for ToggleIncognito, which may be the first to need them
	if incognito {
		kd.Incognito = true
		return nil
	}
	err := kd.EnablePersistentIdentity(configDir, opts)
	if err == nil {
		return nil
	}
	if identity.Saved(configDir) {
		kd.logger.Error("Saved identity cannot be used, not starting", "error", err)
		return &UnusableIdentityError{Dir: configDir, Cause: err}
	}
	kd.logger.Warn("Failed to enable persistent identity, using ephemeral", "error", err)
	kd.emitEvent("identity_error:" + err.Error())
	return nil
}
