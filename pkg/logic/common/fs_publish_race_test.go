// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

// ABOUTME: InitConnectionResilience starts the conflict-sibling re-announce before
// ABOUTME: setupFilesystem publishes kd.FS; both use kd.mu, so -race sees no race.

package common

import (
	"testing"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
)

// The re-announce reads kd.FS while the connect flow publishes it, as on a
// first connect. Run under -race (make test-race): an unguarded read or write
// of kd.FS fails it.
func TestFSPublishAndSiblingReannounceDoNotRace(t *testing.T) {
	logger := testkit.DiscardLogger()
	for range 50 {
		kd := &KeibiDrop{}
		start, done := make(chan struct{}), make(chan struct{})
		go func() {
			<-start
			kd.announceLocalConflictSiblings(logger)
			close(done)
		}()
		fs := filesystem.NewFS(logger)
		close(start)
		kd.publishFS(fs)
		<-done
	}
}
