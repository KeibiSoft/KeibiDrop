// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// A handle that was open when the friend left must never read a part that was
// never fetched as zeros. The desktop app calls ClearFiles on a disconnect,
// which empties the handle table; the kernel keeps its handles.

package filesystem

import (
	"os"
	"testing"
	"time"

	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
	"github.com/stretchr/testify/require"
)

func verdict(n int, buf []byte, off int64) string {
	if n < 0 {
		return "error"
	}
	if n == 0 {
		return "empty read"
	}
	zeros, right := true, true
	for i := 0; i < n; i++ {
		zeros = zeros && buf[i] == 0
		right = right && buf[i] == fillByte(off+int64(i))
	}
	switch {
	case right:
		return "right"
	case zeros:
		return "ZEROS"
	}
	return "WRONG"
}

func TestHandleOpenAcrossRestart(t *testing.T) {
	const size = int64(64 * 1048576)
	mtime := time.Now().Add(-time.Hour)
	for _, c := range []struct {
		name string
		gone func(*FS)
	}{
		{"desktop app: ClearFiles on disconnect", (*FS).ClearFiles},
		{"kd: CancelInFlight on disconnect", (*FS).CancelInFlight},
	} {
		t.Run(c.name, func(t *testing.T) {
			d, _, prov, _ := newFillDir(t, size)
			fs := NewFS(nopLogger())
			fs.root.Store(d)
			require.NoError(t, d.AddRemoteFile(d.logger, "/big.bin", "big.bin", remoteStat(size, mtime)))

			fi := &winfuse.FileInfo_t{}
			fi.Flags = os.O_RDONLY
			require.Equal(t, 0, d.OpenEx("/big.bin", fi))
			buf := make([]byte, 65536)
			require.Equal(t, "right", verdict(d.Read("/big.bin", buf, 0, fi.Fh), buf, 0))
			time.Sleep(300 * time.Millisecond) // the cache write and its sidecar

			// The node leaves.
			d.SetStreamProvider(func() types.FileStreamProvider { return nil })
			c.gone(fs)
			gap := int64(20 * 1048576)
			clear(buf)
			inGap := verdict(d.Read("/big.bin", buf, gap, fi.Fh), buf, gap)

			// It comes back and announces the same file. The session is healthy.
			d.SetStreamProvider(func() types.FileStreamProvider { return prov })
			require.NoError(t, d.AddRemoteFile(d.logger, "/big.bin", "big.bin", remoteStat(size, mtime)))
			var st winfuse.Stat_t
			require.Equal(t, 0, d.Getattr("/big.bin", &st, 0))
			off := int64(40 * 1048576)
			clear(buf)
			old := verdict(d.Read("/big.bin", buf, off, fi.Fh), buf, off)

			fresh := &winfuse.FileInfo_t{}
			fresh.Flags = os.O_RDONLY
			require.Equal(t, 0, d.OpenEx("/big.bin", fresh))
			off2 := int64(50 * 1048576)
			clear(buf)
			now := verdict(d.Read("/big.bin", buf, off2, fresh.Fh), buf, off2)
			t.Logf("held handle in the gap: %s | held handle after the reconnect: %s | new handle: %s", inGap, old, now)

			for _, v := range []string{inGap, old, now} {
				if v != "right" && v != "error" {
					t.Errorf("a part that was never fetched came back as %q without an error", v)
				}
			}
		})
	}
}
