// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"context"
	"sync"
	"testing"
	"time"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// recordingNotifyClient records every notification that reaches the wire.
type recordingNotifyClient struct {
	*blockingNotifyClient
	mu   sync.Mutex
	sent []*bindings.NotifyRequest
}

func (c *recordingNotifyClient) BatchNotify(_ context.Context, r *bindings.BatchNotifyRequest, _ ...grpc.CallOption) (*bindings.BatchNotifyResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sent = append(c.sent, r.Notifications...)
	return &bindings.BatchNotifyResponse{}, nil
}

func (c *recordingNotifyClient) Notify(_ context.Context, r *bindings.NotifyRequest, _ ...grpc.CallOption) (*bindings.NotifyResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sent = append(c.sent, r)
	return &bindings.NotifyResponse{}, nil
}

// typesFor lists the types sent for path, in order.
func (c *recordingNotifyClient) typesFor(path string) []bindings.NotifyType {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []bindings.NotifyType
	for _, r := range c.sent {
		if r.Path == path {
			out = append(out, r.Type)
		}
	}
	return out
}

// newWorkerKD starts the real notify worker (no mount) with a client that
// records the wire.
func newWorkerKD(t *testing.T) (*KeibiDrop, *recordingNotifyClient) {
	t.Helper()
	kd := newTestKD(t)
	rec := &recordingNotifyClient{blockingNotifyClient: &blockingNotifyClient{
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
	}}
	kd.session.GRPCClient = rec
	kd.ReconnectManager = session.NewReconnectManager(kd.session, kd.logger)
	t.Cleanup(func() { kd.ReconnectManager.Stop() })
	require.NoError(t, kd.setupFilesystem(kd.logger, nil))
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(kd.notifyCh) }) })
	return kd, rec
}

// flushed queues an announce after every event so far and waits for it. The
// worker sends all entries whose debounce has passed in one batch, so every
// earlier event has left, or been dropped, once this one is on the wire.
func flushed(t *testing.T, change func(types.FileEvent), rec *recordingNotifyClient) {
	t.Helper()
	change(types.FileEvent{Path: "/marker.txt", Action: types.AddFile})
	testkit.Eventually(t, 3*time.Second, 5*time.Millisecond, func() bool { return len(rec.typesFor("/marker.txt")) == 1 },
		"the announce queued after every event")
}

// Created, changed and deleted inside the debounce window, a file the friend
// never heard of sends nothing, the delete included. Each variant has its
// control: once an announce has left, the delete goes out.
func TestNotifyWorker_UnsentFileSendsNothing(t *testing.T) {
	kd, rec := newWorkerKD(t)
	change := kd.FS.OnLocalChange

	// create, write, close (fresh ADD), edit (ADD), truncate (EDIT), delete
	change(types.FileEvent{Path: "/tmp.txt", Action: types.AddFile, Fresh: true})
	change(types.FileEvent{Path: "/tmp.txt", Action: types.AddFile})
	change(types.FileEvent{Path: "/tmp.txt", Action: types.EditFile})
	change(types.FileEvent{Path: "/tmp.txt", Action: types.RemoveFile, Fresh: true})
	// deleted while open, before any announce
	change(types.FileEvent{Path: "/scratch.bin", Action: types.RemoveFile, Fresh: true, Unannounced: true})

	// control: the announce leaves first, so the friend knows the file
	change(types.FileEvent{Path: "/kept.txt", Action: types.AddFile, Fresh: true})
	testkit.Eventually(t, 3*time.Second, 10*time.Millisecond, func() bool { return len(rec.typesFor("/kept.txt")) == 1 },
		"the control's announce")
	change(types.FileEvent{Path: "/kept.txt", Action: types.RemoveFile, Fresh: true})

	// control: a file the friend may know (not fresh) still sends its delete
	change(types.FileEvent{Path: "/old.txt", Action: types.AddFile})
	change(types.FileEvent{Path: "/old.txt", Action: types.RemoveFile})

	// control: renamed onto a name the friend may know, then deleted
	change(types.FileEvent{Path: "/a.tmp", Action: types.AddFile, Fresh: true})
	change(types.FileEvent{Path: "/a.txt", OldPath: "/a.tmp", Action: types.RenameFile})
	change(types.FileEvent{Path: "/a.txt", Action: types.RemoveFile, Fresh: true})

	flushed(t, change, rec)
	require.Empty(t, rec.typesFor("/tmp.txt"), "created, changed and deleted inside the window")
	require.Empty(t, rec.typesFor("/scratch.bin"), "deleted before any announce")
	require.Equal(t, []bindings.NotifyType{bindings.NotifyType_ADD_FILE, bindings.NotifyType_REMOVE_FILE},
		rec.typesFor("/kept.txt"))
	require.Equal(t, []bindings.NotifyType{bindings.NotifyType_REMOVE_FILE}, rec.typesFor("/old.txt"))
	require.Equal(t, []bindings.NotifyType{bindings.NotifyType_RENAME_FILE, bindings.NotifyType_REMOVE_FILE},
		rec.typesFor("/a.txt"))
	rec.mu.Lock()
	for _, r := range rec.sent {
		require.Less(t, int32(r.Type), int32(markFresh), "a worker-local mark reached the wire: %v", r.Type)
	}
	rec.mu.Unlock()
	waitForNotifiesDrained(t, kd, 2*time.Second)
}

// A folder made here and removed before its ADD_DIR left sends nothing. Once
// the ADD_DIR left, or without the mark, the removal goes out.
func TestNotifyWorker_UnsentFolderSendsNothing(t *testing.T) {
	kd, rec := newWorkerKD(t)
	change := kd.FS.OnLocalChange

	change(types.FileEvent{Path: "/tmpdir", Action: types.AddDir, Fresh: true})
	change(types.FileEvent{Path: "/tmpdir", Action: types.RemoveDir, Fresh: true})

	change(types.FileEvent{Path: "/kept", Action: types.AddDir, Fresh: true})
	testkit.Eventually(t, 3*time.Second, 10*time.Millisecond, func() bool { return len(rec.typesFor("/kept")) == 1 },
		"the control's ADD_DIR")
	change(types.FileEvent{Path: "/kept", Action: types.RemoveDir, Fresh: true})

	change(types.FileEvent{Path: "/shared", Action: types.AddDir, Fresh: true})
	change(types.FileEvent{Path: "/shared", Action: types.RemoveDir})

	flushed(t, change, rec)
	require.Empty(t, rec.typesFor("/tmpdir"), "made and removed before its ADD_DIR left")
	both := []bindings.NotifyType{bindings.NotifyType_ADD_DIR, bindings.NotifyType_REMOVE_DIR}
	require.Equal(t, both, rec.typesFor("/kept"))
	require.Equal(t, both, rec.typesFor("/shared"))
	waitForNotifiesDrained(t, kd, 2*time.Second)
}
