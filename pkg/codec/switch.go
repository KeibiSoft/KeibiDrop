// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.
//
// ABOUTME: The kill switch: whether this process packs frames and advertises
// ABOUTME: the codec caps. Off until a host or the environment turns it on.

package codec

import (
	"os"
	"strings"
	"sync/atomic"

	"github.com/KeibiSoft/KeibiDrop/pkg/session"
)

// The switch is process-wide, like the caps it governs: a host sets it from its
// config, a process without one from KD_COMPRESSION=on or
// KEIBIDROP_COMPRESSION=on at start. Default off: no codec cap, nothing packed.
var enabled atomic.Bool

func init() {
	for _, name := range []string{"KEIBIDROP_COMPRESSION", "KD_COMPRESSION"} {
		v := strings.ToLower(strings.TrimSpace(os.Getenv(name)))
		if v == "" {
			continue
		}
		SetEnabled(v != "0" && v != "false" && v != "no" && v != "off")
		return
	}
}

// Enabled reports whether this process packs frames for peers that decode
// them. A process with the switch off never fills `frames` on the wire, and
// decodes what it is sent either way.
func Enabled() bool { return enabled.Load() }

// SetEnabled turns the switch on or off for this process. On advertises the
// codec caps from then on (AdvertiseCap is sticky); off stops packing but
// leaves advertised caps until the next start.
func SetEnabled(on bool) {
	enabled.Store(on)
	if on {
		for _, c := range Caps() {
			session.AdvertiseCap(c)
		}
	}
}

// Caps lists what this build decodes, in id order, one string per codec. They
// are advertised only while the switch is on.
func Caps() []string { return []string{CapZstd1, CapDeflate, CapZero} }

// PolicyFor is what this side may pack for a peer: the codecs the peer's caps
// name, when the switch is on here; the zero policy otherwise. phone marks a
// peer of kind "phone" for the governor's budget.
func PolicyFor(caps []string, phone bool) Policy {
	if !Enabled() {
		return Policy{}
	}
	return Policy{Peer: ParseSet(caps), Phone: phone}
}
