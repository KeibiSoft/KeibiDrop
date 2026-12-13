// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/stretchr/testify/require"
)

// A re-add of a shared file that changed on disk names the version the friend
// was offered, so a friend's own edit stays as a conflict copy. A first add and
// a redelivery declare no base.
func TestAddFile_ReaddOfChangedFileCarriesPreviousBase(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "shared.bin")
	writeFile(t, p, []byte("version one"))
	first := time.Now().Add(-time.Hour).Truncate(time.Second)
	require.NoError(t, os.Chtimes(p, first, first))
	kd, cli := newScanTestKD(t, dir)

	require.NoError(t, kd.AddFile(p))
	require.NoError(t, kd.AddFile(p))
	writeFile(t, p, []byte("version two, longer"))
	second := first.Add(time.Minute)
	require.NoError(t, os.Chtimes(p, second, second))
	require.NoError(t, kd.AddFile(p))

	cli.mu.Lock()
	reqs := append([]*bindings.NotifyRequest(nil), cli.reqs...)
	cli.mu.Unlock()
	require.Len(t, reqs, 3)
	require.Zero(t, reqs[0].BaseMtimeNs, "a first add declares no base")
	require.Zero(t, reqs[1].BaseMtimeNs, "a redelivery of the same version declares no base")
	require.EqualValues(t, first.UnixNano(), reqs[2].BaseMtimeNs,
		"a re-add of a changed file names the version the friend was offered")
	require.EqualValues(t, second.UnixNano(), reqs[2].Attr.ModificationTime)
}
