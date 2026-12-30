//go:build cgo || windows || !(linux || darwin)
// +build cgo windows !linux,!darwin

/*
 * topfolder_bench_test.go
 *
 * Copyright 2026 KeibiSoft S.R.L.
 * SPDX-License-Identifier: AGPL-3.0-only
 */

package fuse

import "testing"

// nopFS answers Read and Getattr at once, so a benchmark through it measures
// only what sits in front of it.
type nopFS struct{ FileSystemBase }

func (nopFS) Read(path string, buff []byte, ofst int64, fh uint64) int { return len(buff) }
func (nopFS) Getattr(path string, st *Stat_t, fh uint64) int {
	st.Mode, st.Size = S_IFREG|0o644, 5
	return 0
}

// The fixed top folder costs one path check per call. These benchmarks put a
// number on it next to the same call without the wrapper.
func BenchmarkTopFolder_ReadDirect(b *testing.B) {
	fs, buf := &nopFS{}, make([]byte, 64<<10)
	for i := 0; i < b.N; i++ {
		fs.Read("/photos/2026/img_0001.jpg", buf, 0, 1)
	}
}

func BenchmarkTopFolder_ReadWrapped(b *testing.B) {
	fs, buf := newTopFolderFS(&nopFS{}, "Teleport", false), make([]byte, 64<<10)
	for i := 0; i < b.N; i++ {
		fs.Read("/Teleport/photos/2026/img_0001.jpg", buf, 0, 1)
	}
}

func BenchmarkTopFolder_GetattrDirect(b *testing.B) {
	fs := &nopFS{}
	var st Stat_t
	for i := 0; i < b.N; i++ {
		fs.Getattr("/photos/2026/img_0001.jpg", &st, 1)
	}
}

func BenchmarkTopFolder_GetattrWrappedCaseFolding(b *testing.B) {
	fs := newTopFolderFS(&nopFS{}, "Teleport", true)
	var st Stat_t
	for i := 0; i < b.N; i++ {
		fs.Getattr("/teleport/photos/2026/img_0001.jpg", &st, 1)
	}
}
