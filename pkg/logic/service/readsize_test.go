// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

// ABOUTME: Tests clampReadSize, which bounds a peer-requested read length
// ABOUTME: to the serve buffer and fails closed on a 32-bit negative wrap.

package service

import (
	"math"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/pkg/config"
)

func TestClampReadSize(t *testing.T) {
	cases := []struct{ size, bufLen, want int }{
		{10, 100, 10},             // normal
		{100, 100, 100},           // exact
		{200, 100, 100},           // oversized -> bufLen
		{0, 100, 0},               // zero
		{-1, 100, 100},            // negative wrap -> bufLen (the crash the finding is about)
		{math.MinInt32, 100, 100}, // int32 min, what int(large uint32) yields on 32-bit
	}
	for _, c := range cases {
		if got := clampReadSize(c.size, c.bufLen); got != c.want {
			t.Errorf("clampReadSize(%d, %d) = %d, want %d", c.size, c.bufLen, got, c.want)
		}
	}
}

func TestSafeReadOffset(t *testing.T) {
	cases := []struct {
		in   uint64
		want int64
		ok   bool
	}{
		{0, 0, true},
		{4096, 4096, true},
		{math.MaxInt64, math.MaxInt64, true},
		{1 << 63, 0, false},        // wraps negative through int64
		{math.MaxUint64, 0, false}, // the -1 case
	}
	for _, c := range cases {
		got, ok := safeReadOffset(c.in)
		if ok != c.ok || got != c.want {
			t.Errorf("safeReadOffset(%d) = (%d, %v), want (%d, %v)", c.in, got, ok, c.want, c.ok)
		}
	}
}

// streamBufSize gives StreamFile one block, or less when the file holds less.
func TestStreamBufSize(t *testing.T) {
	const block = config.BlockSize
	cases := []struct {
		name            string
		fileSize, start uint64
		want            int
	}{
		{"an empty file", 0, 0, 0},
		{"a small file", 64 << 10, 0, 64 << 10},
		{"a small file resumed in the middle", 64 << 10, 60 << 10, 4 << 10},
		{"one byte under a block", block - 1, 0, block - 1},
		{"exactly one block", block, 0, block},
		{"a large file", 10 * block, 0, block},
		{"a large file near its end", 10 * block, 10*block - 7, 7},
		{"a start at the end", 100, 100, 0},
		{"a start past the end", 100, 101, 0},
		{"a start far past the end", 100, math.MaxUint64, 0},
	}
	for _, c := range cases {
		if got := streamBufSize(c.fileSize, c.start); got != c.want {
			t.Errorf("%s: streamBufSize(%d, %d) = %d, want %d", c.name, c.fileSize, c.start, got, c.want)
		}
	}
}
