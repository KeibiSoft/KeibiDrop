// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: The WebRTC lane on builds without pion (wasm, mobile): the desktop entry points
// ABOUTME: refuse, so the connect flow takes the other lanes, and nothing of pion is compiled.

//go:build js || android || ios

package rtc

import (
	"context"
	"errors"
)

// Available says this build carries no pion; the browser peer has its own
// WebRTC stack and the mobile apps keep the bridge.
const Available = false

// ErrUnavailable is Dial or Accept on a build without the lane.
var ErrUnavailable = errors.New("rtc: the WebRTC lane is not in this build")

// Dial refuses on this build.
func Dial(context.Context, *Signaler, Config) (*Legs, error) { return nil, ErrUnavailable }

// Accept refuses on this build.
func Accept(context.Context, *Signaler, Message, Config) (*Legs, error) {
	return nil, ErrUnavailable
}
