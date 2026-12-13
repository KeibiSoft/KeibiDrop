// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"context"
	"errors"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"net"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	"github.com/stretchr/testify/require"
)

// The person accepts a device's card on the open listener, then cancels before
// the other person answered. The picked device must hear that this side is
// gone: its connection ends, so its own prompt comes down.
func TestOpenLAN_CancelAfterOurAcceptEndsThePickedDevicesConnection(t *testing.T) {
	kd, creator := openCreator(t)
	ctx, cancel := context.WithCancel(context.Background())
	kd.inflight = &inflightConnect{origin: originListen, abortCtx: ctx, abortCancel: cancel, done: make(chan struct{})}
	dev := newLocalModePeer(t)
	done := make(chan error, 1)
	go func() { done <- kd.acceptLocalKeyExchange(kd.logger) }()

	c, err := session.DialWithStableAddr("tcp", creator.addr(), 15*time.Second, testkit.TestLogger(t))
	require.NoError(t, err)
	defer c.Close()
	ks, err := session.ExchangeKeysLocal(dev.s, c, true)
	require.NoError(t, err)
	requireCards(t, kd, 1, "the device's card")

	require.NoError(t, kd.AcceptRequest(dev.s.OwnFingerprint))
	require.NoError(t, ks.ReadDecision(), "the device hears our accept and still waits for its own person")

	cancel()
	require.ErrorIs(t, answer(t, done, "the create"), ErrConnectCancelled)

	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	var b [1]byte
	_, rerr := c.Read(b[:])
	var ne net.Error
	require.False(t, errors.As(rerr, &ne) && ne.Timeout(), "the picked device was left on an open connection after our cancel")
	require.Error(t, rerr)
}
