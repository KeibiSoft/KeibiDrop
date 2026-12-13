// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: The catalog of connection modes and round legs: typed names for what the
// ABOUTME: code used to spell as "lan", "direct" and "bridge" at each use.

package common

// ConnMode is how the session reaches the friend, the value of
// KeibiDrop.ConnectionMode. Its string goes out in the status API ("mode"), the
// logs and the "connection_mode:" event the UIs read, so the values do not change.
type ConnMode string

// The connection modes.
const (
	ModeNone   ConnMode = ""       // not connected yet
	ModeLAN    ConnMode = "lan"    // direct, both ends on one network
	ModeDirect ConnMode = "direct" // direct over the internet
	ModeBridge ConnMode = "bridge" // both legs through a bridge
	// The mixed shape. direct-out is the joiner's view: its outbound leg (its reads)
	// is direct and its inbound comes from the bridge. direct-in is the creator's: it
	// accepted the direct leg and dialed the bridge for its outbound.
	ModeDirectOut ConnMode = "direct-out"
	ModeDirectIn  ConnMode = "direct-in"
)

// modeEvent is the event that tells the UIs the mode.
func modeEvent(m ConnMode) string { return "connection_mode:" + string(m) }

// legVia names the leg a connect round's arrival came on.
type legVia string

// The legs of a connect round.
const (
	viaDirect legVia = "direct" // a direct dial or accept
	viaBridge legVia = "bridge" // the bridge's pair
	viaRTC    legVia = "rtc"    // a browser's WebRTC channels
)
