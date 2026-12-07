// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: The scene: a 128 MiB read through the mount while the ratchet rotates and both TCP
// ABOUTME: legs die after the first read; the rest crosses the lane change and must hash equal.

package tests

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/logic/common"
)

// A long read across key rotations and a lane change keeps every byte. The ratchet
// threshold is 256 KiB, so every write rotates the key. One read fetches near the
// start over TCP, then both TCP legs are closed with the reconnect on. The rest of
// the file is fetched after the kill: over QUIC while the session rebuilds, then
// over whichever lane serves. The file read through the mount must hash to the
// source, and Bob's counters must show that the rest crossed the wire after the
// kill, so no read was served from a block fetched before it. Two modes: on-demand
// 16 MiB blocks (the harness default), and the production 64 MiB read-ahead window.
func TestScene_RekeysAndALaneChangeKeepEveryByte(t *testing.T) {
	if testing.Short() {
		t.Skip("128 MiB scenes with a forced reconnect")
	}
	skipIfNoFUSE(t)
	for _, m := range []struct {
		name        string
		readAheadMB int
		kill        bool
	}{
		{"on-demand blocks, no kill", 0, false},
		{"on-demand blocks, TCP killed", 0, true},
		{"read-ahead 64 MiB, no kill", 64, false},
		{"read-ahead 64 MiB, TCP killed", 64, true},
	} {
		t.Run(m.name, func(t *testing.T) { laneChangeScene(t, m.name, m.readAheadMB, m.kill) })
	}
}

// laneChangeScene runs one arm. Without kill it is the control: the same reads on a
// session that stays up. KD_SCENE_SAMPLES_OUT=<file> appends one JSON line per read.
func laneChangeScene(t *testing.T, arm string, readAheadMB int, kill bool) {
	t.Setenv("KEIBIDROP_PREFETCH_ON_OPEN", "0") // every byte is fetched on demand or by the window
	forceFrequentRatchet(t, 256<<10)
	tp := SetupFUSEPeerPairPreConnect(t, 180*time.Second, func(alice, _ *common.KeibiDrop, _, _ string) {
		alice.ReadAheadWindowMB = readAheadMB
	})
	waitForFUSEMount(t, tp.AliceMountDir, 15*time.Second)
	requireResilienceReady(t, tp)
	require.NoError(t, testkit.Poll(30*time.Second, 100*time.Millisecond, tp.Alice.QUICControlConnected, "Alice's QUIC lane to come up"))

	// Seeded random bytes: the codec cannot shrink them, so the wire carries every
	// byte and the ratchet, which counts wire bytes, rotates on every write.
	const size = 128 << 20
	const block = 16 << 20 // filesystem.ReadAheadBlock: one on-demand fetch
	content := make([]byte, size)
	_, _ = rand.NewChaCha8([32]byte{'s', 'c', 'e', 'n', 'e'}).Read(content)
	want := sha256.Sum256(content)
	const name = "scene.bin"
	src := filepath.Join(tp.BobSaveDir, name)
	require.NoError(t, os.WriteFile(src, content, 0o644))
	require.NoError(t, tp.Bob.AddFile(src))
	mp := filepath.Join(tp.AliceMountDir, name)
	WaitForFileOnMount(t, mp, 15*time.Second)

	epochs := maxWriterEpoch(tp)
	// Counted on the reader: its totals keep every lane it dialled. The
	// sender's total drops an accepted QUIC connection that a newer one
	// replaces (the known gap of WireStatsTotal), and a reconnect that lands
	// in the middle of the read does exactly that.
	aliceGot := func() uint64 { _, b := tp.Alice.WireStatsTotal(); return b }
	f, err := os.Open(mp)
	require.NoError(t, err)
	defer f.Close()

	// The first block, on TCP.
	w0, e0 := aliceGot(), epochs()
	first := make([]byte, 1<<20)
	_, err = io.ReadFull(f, first)
	require.NoError(t, err)
	require.True(t, bytes.Equal(first, content[:len(first)]), "the first read")
	wFirst, qFirst := aliceGot(), tp.Bob.QUICWriterEpoch()
	require.Less(t, wFirst-w0, uint64(3*block), "the fetches before the kill stay near the first block")

	if kill {
		in, out := tp.Alice.KDSvc.Session.BothConns()
		require.NotNil(t, in)
		require.NotNil(t, out)
		_ = in.Close() // The reconnect stays on: the session rebuilds while the reads go on.
		_ = out.Close()
	}
	var samples *os.File
	if p := os.Getenv("KD_SCENE_SAMPLES_OUT"); p != "" {
		samples, err = os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		require.NoError(t, err)
		defer samples.Close() //nolint:errcheck // best-effort diagnostics sink
	}

	// The whole file from the start: the first block is local, the rest crosses the change.
	_, err = f.Seek(0, io.SeekStart)
	require.NoError(t, err)
	h := sha256.New()
	buf := make([]byte, 1<<20)
	var total int64
	var worst time.Duration
	var slow []string
	maxEpoch := epochs()
	start := time.Now()
	for {
		t0 := time.Now()
		n, rerr := f.Read(buf)
		d := time.Since(t0)
		if n > 0 {
			if !bytes.Equal(buf[:n], content[total:total+int64(n)]) {
				t.Fatalf("wrong bytes at offset %d", total)
			}
			h.Write(buf[:n])
			if d > worst {
				worst = d
			}
			if samples != nil {
				fmt.Fprintf(samples, "{\"arm\":%q,\"off_mib\":%d,\"dur_us\":%d,\"epoch\":%d}\n", arm, total>>20, d.Microseconds(), epochs())
			}
			if d > 20*time.Millisecond && len(slow) < 10 {
				slow = append(slow, fmt.Sprintf("%d MiB %v", total>>20, d.Round(time.Millisecond)))
			}
			total += int64(n)
		}
		if e := epochs(); e > maxEpoch {
			maxEpoch = e
		}
		if rerr == io.EOF {
			break
		}
		require.NoError(t, rerr, "a read failed at offset %d", total)
	}
	elapsed := time.Since(start)
	afterFirst := aliceGot() - wFirst
	require.Equal(t, int64(size), total)
	require.Equal(t, want[:], h.Sum(nil), "the file read through the mount differs from the source")
	require.GreaterOrEqual(t, afterFirst, uint64(size-3*block), "the rest crossed the wire after the first read")
	require.Greater(t, int(maxEpoch)-int(e0), 8, "the key rotated many times during the read")
	require.NoError(t, testkit.Poll(60*time.Second, 200*time.Millisecond, tp.Alice.QUICControlConnected, "the QUIC lane to be up after the change"))
	t.Logf("SCENE arm=%q read-ahead=%d MiB bytes=%d MiB, after the first read %d MiB in %v, key epoch %d -> %d, bob QUIC epoch %d -> %d, worst read %v, reads over 20 ms: %v",
		arm, readAheadMB, size>>20, afterFirst>>20, elapsed.Round(time.Millisecond), e0, maxEpoch, qFirst, tp.Bob.QUICWriterEpoch(),
		worst.Round(time.Millisecond), slow)
}
