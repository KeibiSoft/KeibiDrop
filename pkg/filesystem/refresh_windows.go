//go:build windows

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

package filesystem

import (
	"context"
)

// platformRefresh: WinFsp tells Explorer (and any other directory watcher)
// through its change notification. Each call takes WinFsp's rename lock, so
// it runs only from the refresher goroutine, batched. Destroy cancels ctx and
// waits for this loop, so it stops after the notify in progress. This is the
// only Notify on Windows: kernel_cache_stub.go keeps pushKernelChange a no-op
// there, so no path is notified twice.
func (fs *FS) platformRefresh(string) func(context.Context, map[string]PeerChange) {
	return func(ctx context.Context, batch map[string]PeerChange) {
		host := fs.host.Load()
		if host == nil {
			return
		}
		for p, c := range batch {
			if ctx.Err() != nil {
				return
			}
			host.Notify(p, notifyAction(c))
		}
	}
}
