// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: The status line names a friend that stopped answering from the first
// ABOUTME: unanswered heartbeat; before, it said "slow link" until the verdict.

package common

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	kbc "github.com/KeibiSoft/KeibiDrop/pkg/crypto"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// frozenFriendClient answers no heartbeat, as a friend whose daemon froze.
type frozenFriendClient struct {
	bindings.KeibiServiceClient
}

func (frozenFriendClient) Heartbeat(context.Context, *bindings.HeartbeatRequest, ...grpc.CallOption) (*bindings.HeartbeatResponse, error) {
	return nil, errors.New("no answer")
}

func TestSessionState_NotAnsweringText(t *testing.T) {
	require.Equal(t, "Connected via relay, paid lane, but nas is not answering",
		notAnsweringText(connectedText("bridge", true, false, false), "nas"))
	require.Equal(t, "Connected directly, but the other side is not answering",
		notAnsweringText(connectedText("direct", false, false, false), ""))
}

// Seen 2026-12-13: a friend froze and kd status said "Connected via relay,
// paid lane, slow link" until the verdict about 20 s later. From the first
// unanswered heartbeat the line names the friend.
func TestSessionState_AFriendThatStoppedAnsweringIsNamed(t *testing.T) {
	near, far := net.Pipe()
	t.Cleanup(func() { _ = near.Close(); _ = far.Close() })
	sess := &session.Session{}
	sess.SetOutboundConn(session.NewSecureConn(near, testkit.RandBytes(t, 32), kbc.CipherChaCha20, session.NoncePrefixOutbound))

	hm := session.NewHealthMonitor(sess, frozenFriendClient{}, testkit.DiscardLogger())
	hm.Interval, hm.Timeout, hm.MaxFailures = 5*time.Millisecond, 5*time.Millisecond, 1<<20 // no verdict in this test
	hm.Start()
	t.Cleanup(hm.Stop)

	kd := &KeibiDrop{logger: quietLogger(), wallet: &TokenWallet{}, AutoConnectPeer: "intel", HealthMonitor: hm}
	kd.ConnectionMode = ModeBridge
	kd.running.Store(true)

	testkit.Eventually(t, 5*time.Second, 5*time.Millisecond, func() bool {
		return kd.SessionState().Text == "Connected via relay, free lane, but intel is not answering"
	}, "the status line names the friend that stopped answering")
	require.Equal(t, StateConnected, kd.SessionState().State, "the state stays connected: only the text changes")
}

// An own device is armed by its fingerprint, which stays the same when its
// name changes. With no session the status line fell back to that raw value:
// "Waiting for CXY7dq2...", "CXY7dq2... is away". It names the saved contact.
func TestSessionState_AnArmedFingerprintShowsTheContactsName(t *testing.T) {
	kd := newAutoConnectTestKD(t)
	kd.AutoConnectPeer = peerCodeN(1)
	kd.emitConnectStatus("Waiting for peer...")
	require.Equal(t, "Waiting for dataset-box", kd.SessionState().Text)

	kd.AutoConnectPeer = "dataset-box" // a name a person typed stays as typed
	require.Equal(t, "Waiting for dataset-box", kd.SessionState().Text)
}
