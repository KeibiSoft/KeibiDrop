// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package testkit

import (
	"context"
	"fmt"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/KeibiSoft/KeibiDrop/internal/seam"
)

func TestSwap_RestoresTheOldValueAtCleanup(t *testing.T) {
	s := seam.New(1)
	t.Run("swapped", func(t *testing.T) {
		Swap(t, s, 2)
		require.Equal(t, 2, s.Load())
	})
	require.Equal(t, 1, s.Load())
}

// recTB records the lines and the cleanups a helper gives a test.
type recTB struct {
	testing.TB
	logs     []string
	cleanups []func()
}

func (r *recTB) Helper()          {}
func (r *recTB) Log(args ...any)  { r.logs = append(r.logs, fmt.Sprint(args...)) }
func (r *recTB) Cleanup(f func()) { r.cleanups = append(r.cleanups, f) }

func TestTestLogger_SendsInfoAndAboveToTLog(t *testing.T) {
	t.Setenv("KD_TEST_LOG", "")
	rec := &recTB{TB: t}
	log := TestLogger(rec)
	log.Debug("dropped")
	log.Info("kept", "k", "v")
	require.Len(t, rec.logs, 1)
	require.Contains(t, rec.logs[0], "msg=kept k=v")
}

// t.Log panics after the test ends, so a line an engine goroutine logs after
// the cleanups is dropped.
func TestTestLogger_DropsLinesAfterTheCleanups(t *testing.T) {
	t.Setenv("KD_TEST_LOG", "")
	rec := &recTB{TB: t}
	log := TestLogger(rec)
	for _, f := range rec.cleanups {
		f()
	}
	log.Info("late")
	require.Empty(t, rec.logs)
}

func TestTestLogger_KDTestLogShowsEveryLevel(t *testing.T) {
	t.Setenv("KD_TEST_LOG", "1")
	rec := &recTB{TB: t}
	log := TestLogger(rec)
	require.True(t, log.Enabled(context.Background(), slog.LevelDebug))
	require.Empty(t, rec.cleanups, "stderr needs no cleanup")
}
