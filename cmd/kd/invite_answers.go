// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
//
// ABOUTME: The daemon waits for the answers to its open invites by itself, as
// ABOUTME: the desktop app and the phone do; kd invite-wait takes them in order.

package main

import (
	"context"
	"log/slog"
	"sync"

	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
	"github.com/KeibiSoft/KeibiDrop/pkg/logic/common"
)

// inviteWaiter is the part of common.InviteWaiter the daemon uses; a test
// swaps it.
type inviteWaiter interface {
	Start()
	StopIfIdle()
}

// daemonInvites keeps one wait for the answers to the open invites running
// inside the daemon. Without it an invite made by `kd invite` was answered
// only while someone ran `kd invite-wait`: the other side's join waited in
// its bridge room until it gave up (seen 2026-12-13 between two Macs). The
// answers queue up for invite-wait, oldest first, also one that came before
// invite-wait ran.
type daemonInvites struct {
	waiter inviteWaiter

	mu      sync.Mutex
	queue   []inviteResult      // answers and failures no invite-wait took yet
	waiting []chan inviteResult // invite-wait calls, in the order they came
}

type inviteResult struct {
	ans *common.InviteAnswer
	err error
}

// maxQueuedInviteResults bounds the answers that nobody asks for.
const maxQueuedInviteResults = 16

// invites is the daemon's wait; runDaemon sets it. Nil in a test that does
// not set it: invite-wait then waits on the engine itself.
var invites *daemonInvites

func newDaemonInvites(ctx context.Context, kd *common.KeibiDrop, logger *slog.Logger) *daemonInvites {
	d := &daemonInvites{}
	d.waiter = common.NewInviteWaiter(ctx, kd, func(ans *common.InviteAnswer) {
		fp := ans.Fingerprint
		if len(fp) > 8 {
			fp = fp[:8]
		}
		logger.Info("Invite answered", "peer", fp, "auto", ans.Auto)
		if err := armIfOwnDevice(kd, ans.Fingerprint, ans.Trust); err != nil {
			logger.Warn("Could not make the new device the one to reconnect to", "error", err)
		}
		d.put(inviteResult{ans: ans})
	}, func(err error) {
		logger.Warn("Waiting for an invite answer failed", "error", err)
		d.put(inviteResult{err: err})
	})
	return d
}

// created starts the wait after an invite was made, or at the start of the
// daemon for the invites an earlier run left open.
func (d *daemonInvites) created() { d.waiter.Start() }

// cancelled ends the wait when no invite is open any more.
func (d *daemonInvites) cancelled() { d.waiter.StopIfIdle() }

func (d *daemonInvites) put(r inviteResult) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.waiting) > 0 {
		w := d.waiting[0]
		d.waiting = d.waiting[1:]
		w <- r // buffered for one: never blocks
		return
	}
	d.queue = append(d.queue, r)
	if len(d.queue) > maxQueuedInviteResults {
		d.queue = d.queue[len(d.queue)-maxQueuedInviteResults:]
	}
}

// pending reports whether an answer or a failure waits to be taken.
func (d *daemonInvites) pending() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.queue) > 0
}

// take returns the oldest answer or failure, and waits for one until ctx ends.
func (d *daemonInvites) take(ctx context.Context) (*common.InviteAnswer, error) {
	d.mu.Lock()
	if len(d.queue) > 0 {
		r := d.queue[0]
		d.queue = d.queue[1:]
		d.mu.Unlock()
		return r.ans, r.err
	}
	ch := make(chan inviteResult, 1)
	d.waiting = append(d.waiting, ch)
	d.mu.Unlock()

	select {
	case r := <-ch:
		return r.ans, r.err
	case <-ctx.Done():
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for i, w := range d.waiting {
		if w == ch {
			d.waiting = append(d.waiting[:i], d.waiting[i+1:]...)
			return nil, ctx.Err()
		}
	}
	// put gave this call a result as ctx ended (it sent under d.mu, so the
	// value is in the buffer): keep it for the next invite-wait.
	d.queue = append([]inviteResult{<-ch}, d.queue...)
	return nil, ctx.Err()
}

// armOwnDevice makes a device the connect-on-start peer (armAutoConnect); a
// test swaps it.
var armOwnDevice = func(kd *common.KeibiDrop, fingerprint string) error {
	_, err := armAutoConnect(kd, fingerprint)
	return err
}

// armIfOwnDevice makes a device of mine that paired through an invite the one
// this daemon connects to by itself, at start and after a drop, when none is
// set yet. Before, only save-contact armed it, so two own devices paired by a
// link stayed apart after either daemon restarted (seen 2026-12-13). A
// friend is never armed: connecting to a friend stays a choice.
func armIfOwnDevice(kd *common.KeibiDrop, fingerprint, trust string) error {
	if trust != identity.TrustMine || fingerprint == "" {
		return nil
	}
	return armOwnDevice(kd, fingerprint)
}
