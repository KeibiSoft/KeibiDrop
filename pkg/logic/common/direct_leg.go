// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

// ABOUTME: The mixed leg shape: a joiner behind a blocked inbound keeps its direct
// ABOUTME: outbound (it carries its reads) and only the return leg rides the bridge.

package common

import (
	"errors"

	"github.com/KeibiSoft/KeibiDrop/pkg/session"
)

var errPeerInboundBlocked = errors.New("joiner advertises a blocked inbound")

// mixedLegs reports the mixed shape on the live mode.
func (kd *KeibiDrop) mixedLegs() bool {
	return kd.ConnectionMode == ModeDirectOut || kd.ConnectionMode == ModeDirectIn
}

// PeerMixedLegs reports that the creator's registration says it keeps a direct leg
// when the joiner's inbound is blocked. A creator without it gets the old behaviour:
// both legs on the bridge.
func (kd *KeibiDrop) PeerMixedLegs() bool { return kd.peerMixedLegs.Load() }

// setModeAfterReconnect keeps ConnectionMode truthful after a reconnect: a session that
// came back through the bridge is a bridge session now (the QUIC lane, the relay
// accounting and the slow-lane notice follow the mode), a mixed one that came back
// mixed keeps its shape. The order of the next outage's attempts follows the shape
// the session was made with (connectMode), not this, so a fallback is retried.
func (kd *KeibiDrop) setModeAfterReconnect(transport session.Transport) {
	if transport != "" {
		// A reconnect comes up on TCP legs or the bridge, never on the WebRTC
		// lane (rtc_leg.go): the lane flag is off until the next connect.
		kd.rtcLane.Store(false)
		// The reconnect's handshake refreshed the peer's caps: the codec
		// policy follows them (empty when the peer stopped advertising).
		kd.setCodecPolicy()
	}
	var mode ConnMode
	switch transport {
	case session.TransportBridge:
		mode = ModeBridge
	case session.TransportDirect:
		if kd.IsLocalMode {
			mode = ModeLAN
		} else {
			mode = ModeDirect
		}
	default:
		return // "" before any reconnect; "mixed" keeps direct-out or direct-in.
	}
	if mode == kd.ConnectionMode {
		return
	}
	kd.logger.Info("Connection mode changed by the reconnect", "from", kd.ConnectionMode, "to", mode)
	kd.ConnectionMode = mode
	kd.emitEvent(modeEvent(mode))
}
