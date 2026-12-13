// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package session

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// countingSink counts the writes a dialer makes: each is one syscall on a real
// socket, and one TCP segment with Nagle off when it fits.
type countingSink struct {
	writeSink
	writes int
}

func (c *countingSink) Write(p []byte) (int, error) {
	c.writes++
	return c.writeSink.Write(p)
}

// The dialer's flight is one write: version 1 sends its length prefix and message
// as one buffer (two writes before), and version 2 sends both with its key
// confirmation (three before). The acceptor still reads them in order.
func TestHandshakeFlight_IsOneWrite(t *testing.T) {
	for _, tc := range []struct {
		name string
		v2   bool
	}{{"version 1", false}, {"version 2", true}} {
		t.Run(tc.name, func(t *testing.T) {
			resetReplayMemoriesForTest()
			t.Cleanup(resetReplayMemoriesForTest)
			alice, bob := legTestPair(t)
			if tc.v2 {
				bob.SetPeerInfo(ProtocolVersion, OwnCaps(), "", "")
			}
			sink := &countingSink{}
			require.NoError(t, PerformOutboundHandshakeOnConn(bob, sink))
			require.Equal(t, 1, sink.writes, "writes in the dialer's flight")
			msg := wireMessage(t, sink.buf.Bytes())
			require.Equal(t, tc.v2, msg.HS == HandshakeV2)
			_, _, err := deliverHandshake(t, alice, sink.buf.Bytes())
			require.NoError(t, err, "the acceptor reads the one-write flight")
		})
	}
}
