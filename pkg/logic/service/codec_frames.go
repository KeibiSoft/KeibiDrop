// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

// ABOUTME: The encode side of the wire codec in the handlers:
// ABOUTME: one packer per opened file, one Pack call at every Send.

package service

import (
	"os"

	"github.com/KeibiSoft/KeibiDrop/internal/seam"
	"github.com/KeibiSoft/KeibiDrop/pkg/codec"
	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
)

// packerGovernor is the governor of the packers: nil is the session's
// Default, whose guards follow the machine. A test that checks packing pins
// it (codec.NewPinnedGovernor): Default's CPU guard counts the whole test
// process, and under the race detector on a small runner it sent frames raw.
var packerGovernor = seam.New[*codec.Governor](nil)

// packerFor is the per-open-file half of the codec: the peer's policy from the
// handshake, plus the file's name and head for the sniff. Nil packs raw: no
// policy, a 0.5.x peer, or the switch off.
func (kd *KeibidropServiceImpl) packerFor(fh *os.File, name string) *codec.Packer {
	if kd.PeerCodec == nil {
		return nil
	}
	p := kd.PeerCodec()
	if p.Peer == 0 {
		return nil
	}
	var head [64]byte
	n, _ := fh.ReadAt(head[:], 0)
	return codec.NewPacker(packerGovernor.Load(), p, name, head[:n])
}

// readKind tells a probe, which a reader waits on, from a read-ahead block by
// the size asked for: the filesystem probes with ProbeFetch and streams with
// ReadAheadBlock.
func readKind(size int) codec.Kind {
	if size <= filesystem.ProbeFetch {
		return codec.KindProbe
	}
	return codec.KindBlock
}
