// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !android

package service

import (
	"reflect"
	"testing"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
)

// Every notification type names each path it touches and what happened to it.
// On FSKit nothing the kernel caches expires, so a path left out stays stale
// for good.
func TestPeerChanges_EveryNotifyType(t *testing.T) {
	type changeCase struct {
		typ  bindings.NotifyType
		want []peerChange
	}
	cases := []changeCase{
		{bindings.NotifyType_ADD_FILE, []peerChange{{"/new", filesystem.PeerAdded}}},
		{bindings.NotifyType_EDIT_FILE, []peerChange{{"/new", filesystem.PeerEdited}}},
		{bindings.NotifyType_ADD_DIR, []peerChange{{"/new", filesystem.PeerDirAdded}}},
		{bindings.NotifyType_REMOVE_DIR, nil}, // removeFriendDir reports it after its buffer
		{bindings.NotifyType_RENAME_FILE, []peerChange{{"/old", filesystem.PeerRemoved}, {"/new", filesystem.PeerAdded}}},
		{bindings.NotifyType_RENAME_DIR, []peerChange{{"/old", filesystem.PeerDirRemoved}, {"/new", filesystem.PeerDirAdded}}},
		{bindings.NotifyType_REMOVE_FILE, nil}, // executeRemove reports it after the 1000 ms buffer
	}
	testkit.RunTable(t, cases, func(c changeCase) string { return c.typ.String() },
		func(t *testing.T, c changeCase) error {
			got := peerChanges(&bindings.NotifyRequest{Type: c.typ, Path: "/new", OldPath: "/old"})
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("%v: %v, want %v", c.typ, got, c.want)
			}
			return nil
		})
}
