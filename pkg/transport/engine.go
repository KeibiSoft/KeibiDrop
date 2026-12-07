// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
// ABOUTME: Picks the QUIC engine of the lane: Apple's Network.framework where the build
// ABOUTME: has it, quic-go elsewhere and whenever Network.framework does not connect.

package transport

import (
	"os"
	"time"

	"github.com/KeibiSoft/KeibiDrop/pkg/transport/nwquic"
)

// nwDialBudget bounds the Network.framework attempt of one dial, so quic-go
// still has time in the same dial. A refused certificate fails in milliseconds;
// this covers a silent path.
const nwDialBudget = 3 * time.Second

// useNW reports whether the lane dials through Network.framework: on a Mac it
// does, and quic-go takes over where that fails. KD_QUIC_ENGINE=go forces
// quic-go. The lane listens on quic-go, which answers a peer's path probe.
func useNW() bool {
	return nwquic.Available() && os.Getenv("KD_QUIC_ENGINE") != "go"
}

// EngineOf names the QUIC engine behind a lane conn or listener, for logs.
func EngineOf(x any) string {
	if nf, ok := x.(interface{ NetworkFramework() bool }); ok && nf.NetworkFramework() {
		return "network.framework"
	}
	return "quic-go"
}
