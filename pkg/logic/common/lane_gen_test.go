// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: Each lane event bumps the generation that open stream pools follow,
// ABOUTME: and every FS the engine builds carries that generation.

package common

import (
	"errors"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/config"
	kbc "github.com/KeibiSoft/KeibiDrop/pkg/crypto"
	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
)

// A demoted or stopped QUIC lane bumps the generation; a stop with no lane up
// changes nothing.
func TestLaneGen_QUICDownAndStopBump(t *testing.T) {
	kd := &KeibiDrop{logger: testkit.TestLogger(t)}
	g := kd.laneGen.Load()
	kd.quicControlClient = deadTransport(t)
	kd.demoteQUICControl(kd.quicControlClient, errors.New("lane failed in test"))
	require.Equal(t, g+1, kd.laneGen.Load(), "demote")
	kd.StopQUICControlChannel()
	require.Equal(t, g+1, kd.laneGen.Load(), "a stop with no lane up")
	kd.quicControlClient = liveTransport(t)
	kd.StopQUICControlChannel()
	require.Equal(t, g+2, kd.laneGen.Load(), "stop")
}

// A new TCP client after a reconnect bumps the generation.
func TestLaneGen_NewTCPClientBumps(t *testing.T) {
	kd := &KeibiDrop{logger: testkit.TestLogger(t)}
	s, err := session.InitSession(kd.logger, config.OutboundPort, config.InboundPort)
	require.NoError(t, err)
	near, far := net.Pipe()
	t.Cleanup(func() { _ = near.Close(); _ = far.Close() })
	s.SetOutboundConn(session.NewSecureConn(near, make([]byte, 32), kbc.CipherChaCha20, session.NoncePrefixOutbound))
	kd.session = s
	g := kd.laneGen.Load()
	require.NoError(t, kd.connectGRPCClientWithRetry(2*time.Second))
	t.Cleanup(func() { _ = kd.grpcClientConn.Close() })
	require.Equal(t, g+1, kd.laneGen.Load())
}

// Every FS the engine builds reads the engine's generation.
func TestWireFS_PublishesTheLaneGen(t *testing.T) {
	kd := &KeibiDrop{logger: testkit.TestLogger(t)}
	fs := filesystem.NewFS(kd.logger)
	kd.wireFS(fs)
	require.Same(t, &kd.laneGen, fs.LaneGen)
}
