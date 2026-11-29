// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: Two pion peers pair on the loopback through the relay stub: bytes both ways on both
// ABOUTME: legs, close semantics seen by the far reader, a writer held back by a slow reader.

//go:build !js && !android && !ios

package rtc

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
)

// pairOnLoopback runs an offerer (A) and an answerer (B) through the stub and
// returns both sides' legs.
func pairOnLoopback(t *testing.T, relay *relayStub) (a, b *Legs) {
	t.Helper()
	sigA, err := NewSignaler(nil, relay.URL(), fpA, fpB)
	if err != nil {
		t.Fatal(err)
	}
	sigB, err := NewSignaler(nil, relay.URL(), fpB, fpA)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{Timeout: 20 * time.Second, Loopback: true}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	type res struct {
		legs *Legs
		err  error
	}
	resA := make(chan res, 1)
	go func() {
		l, err := Dial(ctx, sigA, cfg)
		resA <- res{l, err}
	}()
	offer, _, err := AwaitOffer(ctx, sigB, 0)
	if err != nil || offer == nil {
		t.Fatalf("await offer: %v %+v", err, offer)
	}
	b, err = Accept(ctx, sigB, *offer, cfg)
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	ra := <-resA
	if ra.err != nil {
		t.Fatalf("dial: %v", ra.err)
	}
	return ra.legs, b
}

func TestLoopbackBytesBothWaysAndClose(t *testing.T) {
	relay := newRelayStub(500 * time.Millisecond)
	defer relay.Close()
	a, b := pairOnLoopback(t, relay)
	defer a.Close()
	defer b.Close()
	if a.Remote == "" {
		t.Error("the offerer should name the selected far address")
	}

	// A's Out is B's In; B's Out is A's In. A 3 MiB message each way, longer
	// than ChunkSize many times over, read back exactly.
	payload := testkit.RandBytes(t, 3<<20)
	legs := []struct {
		w, r io.ReadWriter
		name string
	}{{a.Out, b.In, "a->b"}, {b.Out, a.In, "b->a"}}
	if err := testkit.GoN(len(legs), func(i int) error {
		l := legs[i]
		write := testkit.Go(func() error { _, err := l.w.Write(payload); return err })
		got := make([]byte, len(payload))
		if _, err := io.ReadFull(l.r, got); err != nil {
			return fmt.Errorf("%s: read: %v", l.name, err)
		}
		if err := write(); err != nil {
			return fmt.Errorf("%s: write: %v", l.name, err)
		}
		if !bytes.Equal(got, payload) {
			return fmt.Errorf("%s: bytes differ", l.name)
		}
		return nil
	})(); err != nil {
		t.Fatal(err)
	}

	// A read deadline on a quiet leg is a timeout error, as on TCP.
	_ = a.In.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	if _, err := a.In.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("deadline: got %v", err)
	}
	_ = a.In.SetReadDeadline(time.Time{})

	// B closes its Out: A's In reads EOF. The peer connection is still up for
	// the other leg until it closes too.
	_ = b.Out.Close()
	var readErr error
	if err := testkit.Within(10*time.Second, "the far close reaching the reader", func() error {
		_, readErr = a.In.Read(make([]byte, 16))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(readErr, io.EOF) {
		t.Fatalf("after the far close, Read got %v, want EOF", readErr)
	}
	if _, err := a.Out.Write([]byte("still up")); err != nil {
		t.Fatalf("the other leg must still write: %v", err)
	}
	got := make([]byte, 8)
	if _, err := io.ReadFull(b.In, got); err != nil || string(got) != "still up" {
		t.Fatalf("the other leg must still read: %v %q", err, got)
	}
}

func TestLoopbackBackpressure(t *testing.T) {
	relay := newRelayStub(500 * time.Millisecond)
	defer relay.Close()
	a, b := pairOnLoopback(t, relay)
	defer a.Close()
	defer b.Close()

	// 16 MiB into a reader that does not read for a while: the writer must
	// block rather than buffer it all, and every byte must arrive in order.
	const size = 16 << 20
	h := sha256.New()
	written := make(chan struct {
		n   int
		err error
	}, 1)
	var sent atomic.Int64
	go func() {
		buf := make([]byte, 256<<10)
		total := 0
		for total < size {
			n := len(buf)
			if size-total < n {
				n = size - total
			}
			_, _ = rand.Read(buf[:n])
			h.Write(buf[:n])
			if _, err := a.Out.Write(buf[:n]); err != nil {
				written <- struct {
					n   int
					err error
				}{total, err}
				return
			}
			total += n
			sent.Store(int64(total))
		}
		written <- struct {
			n   int
			err error
		}{total, nil}
	}()
	// The writer holds once its count stops moving for three polls.
	last, still := int64(-1), 0
	if err := testkit.Poll(10*time.Second, 100*time.Millisecond, func() bool {
		if n := sent.Load(); n == last {
			still++
		} else {
			last, still = n, 0
		}
		return still >= 3
	}, "the writer to hold"); err != nil {
		t.Fatal(err)
	}
	select {
	case w := <-written:
		t.Fatalf("the writer finished %d bytes with nobody reading: no backpressure (err %v)", w.n, w.err)
	default:
	}
	rh := sha256.New()
	n, err := io.CopyN(rh, b.In, size)
	if err != nil || n != size {
		t.Fatalf("read %d of %d: %v", n, size, err)
	}
	w := <-written
	if w.err != nil {
		t.Fatalf("write: %v", w.err)
	}
	if !bytes.Equal(h.Sum(nil), rh.Sum(nil)) {
		t.Fatal("bytes differ after backpressure")
	}
}

func TestDialTimesOutWithoutAnAnswer(t *testing.T) {
	relay := newRelayStub(200 * time.Millisecond)
	defer relay.Close()
	sigA, _ := NewSignaler(nil, relay.URL(), fpA, fpB)
	start := time.Now()
	_, err := Dial(context.Background(), sigA, Config{Timeout: 1500 * time.Millisecond, Loopback: true})
	if err == nil {
		t.Fatal("a dial with no answerer must fail")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("the bound was not kept: %s", d)
	}
	// The offer and the candidates were posted under A's token, for a peer
	// that never came; nothing else was.
	if relay.Posts == 0 {
		t.Fatal("no offer was posted")
	}
}

func TestLegsCloseEndsBothReaders(t *testing.T) {
	relay := newRelayStub(500 * time.Millisecond)
	defer relay.Close()
	a, b := pairOnLoopback(t, relay)
	defer b.Close()
	readers := []io.Reader{b.In, a.In}
	reads := testkit.GoN(len(readers), func(i int) error {
		if _, err := readers[i].Read(make([]byte, 1)); err == nil {
			return errors.New("a reader returned no error after Close")
		}
		return nil
	})
	_ = a.Close()
	if err := testkit.Within(15*time.Second, "both readers waking after Close", reads); err != nil {
		t.Fatal(err)
	}
}
