// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: Compression on by default, shown with two processes built from this
// ABOUTME: tree: packed and byte-exact with both on, raw when one side is off.

package tests

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The switch is process-wide, so each side is a testpeer process. Its
// compression comes from the environment alone: "" is the default, as a
// process with no variable gets it.
func spawnCodecPeer(t *testing.T, relay *MockRelay, portLow int, compression string) *testPeer {
	t.Helper()
	p := spawnPeer(t, getTestPeerBinary(t), map[string]string{
		"RELAY_URL":             relay.URL(),
		"INBOUND_PORT":          strconv.Itoa(getFreePortInRange(t, portLow, portLow+49)),
		"OUTBOUND_PORT":         strconv.Itoa(getFreePortInRange(t, portLow+50, portLow+99)),
		"MOUNT_DIR":             t.TempDir(),
		"SAVE_DIR":              t.TempDir(),
		"USE_FUSE":              "0",
		"LOG_FILE":              filepath.Join(t.TempDir(), "peer.log"),
		"KD_COMPRESSION":        compression,
		"KEIBIDROP_COMPRESSION": "",
	})
	t.Cleanup(func() {
		fmt.Fprintln(p.stdin, "quit")
		done := make(chan error, 1)
		go func() { done <- p.cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = p.cmd.Process.Kill()
			<-done
		}
	})
	return p
}

// connectCodecPeers pairs two testpeers through the mock relay: a creates, b joins.
func connectCodecPeers(t *testing.T, relay *MockRelay, a, b *testPeer) {
	t.Helper()
	afp := strings.TrimPrefix(a.send(t, "fingerprint", 5*time.Second), "FP:")
	bfp := strings.TrimPrefix(b.send(t, "fingerprint", 5*time.Second), "FP:")
	require.Equal(t, "OK", a.send(t, "register "+bfp, 5*time.Second))
	require.Equal(t, "OK", b.send(t, "register "+afp, 5*time.Second))
	created := a.sendAsync(t, "create")
	WaitForCondition(t, 10*time.Second, 50*time.Millisecond, func() bool { return relay.EntryCount() > 0 },
		"waiting for the creator to register on the relay")
	joined := b.sendAsync(t, "join")
	for _, ch := range []chan string{created, joined} {
		select {
		case resp := <-ch:
			require.Equal(t, "CONNECTED", resp)
		case <-time.After(30 * time.Second):
			t.Fatal("timeout: connect")
		}
	}
}

// codecLine is the compression line of kd status, as testpeer prints it.
type codecLine struct {
	Enabled    bool     `json:"enabled"`
	PeerCodecs []string `json:"peer_codecs"`
	Stats      struct {
		EncodeBytes  uint64 `json:"encode_bytes"`
		WireBytes    uint64 `json:"wire_bytes"`
		FramesPacked uint64 `json:"frames_packed"`
		DecodeFrames uint64 `json:"decode_frames"`
	} `json:"stats"`
}

func readCodec(t *testing.T, p *testPeer) codecLine {
	t.Helper()
	resp := p.send(t, "codec", 5*time.Second)
	require.True(t, strings.HasPrefix(resp, "CODEC:"), resp)
	var c codecLine
	require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(resp, "CODEC:")), &c))
	return c
}

func wireRecv(t *testing.T, p *testPeer) uint64 {
	t.Helper()
	resp := p.send(t, "wire", 5*time.Second)
	var sent, recv uint64
	_, err := fmt.Sscanf(resp, "WIRE:%d %d", &sent, &recv)
	require.NoError(t, err, resp)
	return recv
}

// logLines is 4 MiB of log lines from a fixed pattern: every 512 KiB chunk packs.
func logLines() []byte {
	var b bytes.Buffer
	for i := 0; b.Len() < 4<<20; i++ {
		fmt.Fprintf(&b, "2026-11-29T10:%02d:%02d.%03dZ INFO alice read handle=%d offset=%d size=65536 lane=%s\n",
			i/60%60, i%60, i%1000, i%37, i*4096%(1<<30), []string{"tcp", "quic", "bridge"}[i%3])
	}
	return b.Bytes()[:4<<20]
}

// pulled is one pull of the sharer's file by the puller, with the counters
// read on both sides before and after it.
type pulled struct {
	wire, size          uint64
	packed, decoded     uint64
	sharerOut, sharerIn uint64
}

func pullAndCompare(t *testing.T, sharer, puller *testPeer, name string, data []byte) pulled {
	t.Helper()
	src := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(src, data, 0o600))
	require.Equal(t, "OK", sharer.send(t, "add "+src, 10*time.Second))
	remote := ""
	WaitForCondition(t, 30*time.Second, 50*time.Millisecond, func() bool {
		// A line reads "REMOTE:[Remote] Path: /name Size: ... RealPath: ...".
		for _, l := range puller.sendMultiLine(t, "list", "END", 5*time.Second) {
			rest, ok := strings.CutPrefix(l, "REMOTE:[Remote] Path: ")
			if r, _, found := strings.Cut(rest, " Size: "); ok && found && strings.TrimPrefix(r, "/") == name {
				remote = r
				return true
			}
		}
		return false
	}, "waiting for the puller to list "+name)

	s0, p0, w0 := readCodec(t, sharer), readCodec(t, puller), wireRecv(t, puller)
	dst := filepath.Join(t.TempDir(), name)
	require.Equal(t, "OK", puller.send(t, "pull "+remote+" "+dst, 60*time.Second))
	s1, p1, w1 := readCodec(t, sharer), readCodec(t, puller), wireRecv(t, puller)

	got, err := os.ReadFile(dst) // #nosec G304 -- a path in the test's temp dir
	require.NoError(t, err)
	require.True(t, bytes.Equal(data, got), "%s: bytes differ after the pull", name)
	r := pulled{
		wire: w1 - w0, size: uint64(len(data)),
		packed: s1.Stats.FramesPacked - s0.Stats.FramesPacked, decoded: p1.Stats.DecodeFrames - p0.Stats.DecodeFrames,
		sharerIn: s1.Stats.EncodeBytes - s0.Stats.EncodeBytes, sharerOut: s1.Stats.WireBytes - s0.Stats.WireBytes,
	}
	t.Logf("%s: %d bytes, %d on the wire to the puller, %d frames packed, %d decoded", name, r.size, r.wire, r.packed, r.decoded)
	return r
}

// Two peers with the default config: both report the codec on and the
// other's three codecs, and a log crosses packed, byte-exact, both ways.
func TestCompressionDefault_BothSidesPackAndArriveExact(t *testing.T) {
	relay := NewMockRelay()
	t.Cleanup(relay.Close)
	alice := spawnCodecPeer(t, relay, 26700, "")
	bob := spawnCodecPeer(t, relay, 26800, "")
	connectCodecPeers(t, relay, alice, bob)

	for name, p := range map[string]*testPeer{"alice": alice, "bob": bob} {
		c := readCodec(t, p)
		require.True(t, c.Enabled, "%s: compression is on by default", name)
		require.ElementsMatch(t, []string{"zstd1", "deflate", "zero"}, c.PeerCodecs, "%s: the friend decodes all three", name)
	}
	data := logLines()
	for _, dir := range []struct {
		name           string
		sharer, puller *testPeer
	}{{"alice.log", alice, bob}, {"bob.log", bob, alice}} {
		r := pullAndCompare(t, dir.sharer, dir.puller, dir.name, data)
		require.NotZero(t, r.packed, "%s: the sharer packed frames", dir.name)
		require.Equal(t, r.packed, r.decoded, "%s: the puller decoded every packed frame", dir.name)
		require.Less(t, r.wire, r.size/2, "%s: fewer bytes on the wire than in the file", dir.name)
		require.Less(t, r.sharerOut, r.sharerIn, "%s: the sharer sent fewer bytes than it read", dir.name)
	}
}

// One side off (KD_COMPRESSION=off): it advertises no codec, so neither side
// packs, and the log crosses raw and byte-exact both ways.
func TestCompressionDefault_OneSideOffSendsRaw(t *testing.T) {
	relay := NewMockRelay()
	t.Cleanup(relay.Close)
	alice := spawnCodecPeer(t, relay, 26700, "")
	bob := spawnCodecPeer(t, relay, 26800, "off")
	connectCodecPeers(t, relay, alice, bob)

	a, b := readCodec(t, alice), readCodec(t, bob)
	require.True(t, a.Enabled, "alice keeps the default")
	require.Empty(t, a.PeerCodecs, "bob advertises no codec, so alice packs nothing for him")
	require.False(t, b.Enabled, "KD_COMPRESSION=off turns bob off")
	require.Empty(t, b.PeerCodecs, "bob's switch is off, so he packs nothing")

	data := logLines()
	for _, dir := range []struct {
		name           string
		sharer, puller *testPeer
	}{{"alice.log", alice, bob}, {"bob.log", bob, alice}} {
		r := pullAndCompare(t, dir.sharer, dir.puller, dir.name, data)
		require.Zero(t, r.packed, "%s: nothing packed", dir.name)
		require.Zero(t, r.decoded, "%s: nothing to decode", dir.name)
		require.GreaterOrEqual(t, r.wire, r.size, "%s: the whole file on the wire", dir.name)
	}
}
