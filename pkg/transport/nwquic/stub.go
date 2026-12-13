// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
// ABOUTME: Builds without Network.framework (other systems, iOS for now, no cgo):
// ABOUTME: the engine is absent and the QUIC lane uses quic-go.

//go:build !darwin || ios || !cgo

package nwquic

import (
	"context"
	"errors"
	"net"
)

var errUnavailable = errors.New("nwquic: Network.framework is not in this build")

// Available reports whether this build carries the Network.framework engine.
func Available() bool { return false }

// Dial always fails here.
func Dial(context.Context, string, string) (net.Conn, error) { return nil, errUnavailable }

// Listen always fails here.
func Listen(string, string) (net.Listener, error) { return nil, errUnavailable }
