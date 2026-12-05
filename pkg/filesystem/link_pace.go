// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !android

// ABOUTME: Read-ahead spans follow the link: each is sized to land in about
// ABOUTME: SlowFetchNotice at the rate the link delivers, so no read waits long.

package filesystem

import (
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/seam"
)

// spanLandTarget is how long one read-ahead span may take to land. A read that
// meets a span in flight waits for it, so this bounds that wait: it is the time
// the filesystem already reports as a slow fetch (SlowFetchNotice). On a fast
// link a whole block lands well inside it and spans stay ReadAheadBlock; on a
// slow one spans shrink to ProbeFetch. Two spans in flight keep about twice
// this much transfer time on the wire, far more than a round trip on any path
// under two seconds, so the window never turns into a serial chain.
const spanLandTarget = SlowFetchNotice

// rateSampleMin is the smallest fetch that counts towards linkRate. A small
// fetch is mostly a round trip, so it reads a fast far link as a slow one.
const rateSampleMin = 1 << 20

// fetchTook measures a fetch that left at start. A test swaps it for a fixed
// duration, so the rate, and the spans that follow from it, are exact.
var fetchTook = seam.New(time.Since)

// rateRoot is the Dir that holds the mount's link rate: all files share the link.
func (d *Dir) rateRoot() *Dir {
	if d.Root != nil {
		return d.Root
	}
	return d
}

// noteDelivery records that a fetch of n bytes landed took after it left. It
// keeps a running average with weight 1/4 for the new sample; the first sample
// sets it.
func (d *Dir) noteDelivery(n int, took time.Duration) {
	if n < rateSampleMin {
		return
	}
	if took < time.Millisecond {
		took = time.Millisecond
	}
	sample := uint64(float64(n) / took.Seconds())
	r := &d.rateRoot().linkRate
	for {
		old := r.Load()
		next := sample
		if old != 0 {
			next = old - old/4 + sample/4
		}
		if r.CompareAndSwap(old, next) {
			return
		}
	}
}

// windowSpan is the size of the next read-ahead span: what the link delivers in
// spanLandTarget, a whole number of ProbeFetch units between one unit and one
// ReadAheadBlock. With no sample yet it is a whole block, as before.
func (d *Dir) windowSpan() int64 {
	rate := d.rateRoot().linkRate.Load()
	if rate == 0 {
		return int64(ReadAheadBlock)
	}
	span := int64(float64(rate) * spanLandTarget.Seconds())
	span -= span % int64(ProbeFetch)
	return min(max(span, int64(ProbeFetch)), int64(ReadAheadBlock))
}
