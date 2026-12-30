// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
// ABOUTME: A relay without the invite routes answers the create with 404; the
// ABOUTME: person must read that, not "This invite has expired".

package common

import (
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInviteCreate_RelayWithoutInviteRoutes(t *testing.T) {
	kd := newTestKD(t)
	require.NoError(t, kd.EnablePersistentIdentity(t.TempDir(), EnableOpts{}))
	relayedBy(t, http.NotFound)(kd) // what a relay before 0.6.0 answers

	_, err := kd.InviteCreate(InviteFormLink, "")
	require.True(t, errors.Is(err, ErrRelayNoInvites), "got %v", err)
	require.False(t, errors.Is(err, ErrInviteExpired), "a create has no invite that could expire")
}
