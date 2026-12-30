// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: A new friend can displace a connect at any moment: the legs of the old one
// ABOUTME: stay with their own friend, and the friend's code is read under its lock.

package common

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	"github.com/KeibiSoft/KeibiDrop/pkg/transport/rtc"
	"github.com/stretchr/testify/require"
)

// rtcQueues is the relay's /rtc route: one queue per bearer token.
func rtcQueues(t *testing.T) *url.URL {
	t.Helper()
	type message struct {
		Seq  uint64 `json:"seq"`
		Role string `json:"role"`
		Blob string `json:"blob"`
	}
	var mu sync.Mutex
	queues := map[string][]message{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		queue := r.Header.Get("Authorization")
		if r.Method == http.MethodPost {
			var m message
			_ = json.NewDecoder(r.Body).Decode(&m)
			m.Seq = uint64(len(queues[queue]) + 1)
			queues[queue] = append(queues[queue], m)
			_ = json.NewEncoder(w).Encode(m)
			return
		}
		after, _ := strconv.Atoi(r.URL.Query().Get("after"))
		_ = json.NewEncoder(w).Encode(map[string]any{"messages": queues[queue][min(after, len(queues[queue])):]})
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	return u
}

// The count of messages that a leg read from its friend's queue was put down for the
// new friend, so the new friend's first offer could count as read.
func TestWatchRTCLeg_StaysWithTheFriendOfItsConnect(t *testing.T) {
	old, displacer := codeAlice, codeBob
	kd := &KeibiDrop{logger: testkit.TestLogger(t), RelayEndoint: rtcQueues(t)}
	var err error
	kd.session, err = session.InitSession(kd.logger, 26901, 26902)
	require.NoError(t, err)
	kd.session.SetExpectedPeerFingerprint(old)
	leg := kd.rtcHolder()
	require.NotNil(t, leg)

	friend, err := rtc.NewSignaler(http.DefaultClient, kd.RelayEndoint.String(), old, kd.session.OwnFingerprint)
	require.NoError(t, err)
	_, err = friend.Post(t.Context(), rtc.RoleAnswer, rtc.Signal{ID: "an earlier attempt", SentAt: time.Now().UnixMilli()})
	require.NoError(t, err)

	kd.session.SetExpectedPeerFingerprint(displacer)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	arrivals := make(chan roundArrival, 1)
	kd.watchRTCLeg(ctx, kd.logger, leg, time.Second, arrivals)
	require.ErrorIs(t, (<-arrivals).err, os.ErrDeadlineExceeded)
	require.Equal(t, map[string]uint64{old: 1}, kd.rtcCursors)
}

// The legs of a connect read the friend's code from their own goroutines.
func TestPeerFingerprint_IsReadUnderItsLock(t *testing.T) {
	for _, dir := range []string{".", "../../session"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		require.NoError(t, err)
		require.NotEmpty(t, files)
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") || filepath.Base(f) == "session.go" {
				continue
			}
			src, err := os.ReadFile(f) //nolint:gosec // this repository
			require.NoError(t, err)
			require.NotContains(t, string(src), ".ExpectedPeerFingerprint", "%s: call PeerFingerprint", f)
		}
	}
}
