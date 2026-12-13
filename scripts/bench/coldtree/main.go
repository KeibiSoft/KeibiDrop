// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: coldtree: a tree of many files of mixed sizes, then reads of it
// ABOUTME: through a Teleport mount, cold, as a walk or at random, timed.
//
//	coldtree gen  -dir D -files 5000 -total 2G -seed 1
//	coldtree read -root M -manifest D/coldtree.manifest -mode walk|random [-limit N] [-seed 2]
//
// gen writes long-tailed sizes of random bytes into nested folders, with a
// manifest of path, size and xxh3. read opens them through the mount in folder
// or seeded random order, checks each xxh3 and prints the times as JSON.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/zeebo/xxh3"
)

type entry struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
	Hash uint64 `json:"xxh3"`
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: coldtree gen|read [flags]")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "gen":
		gen(os.Args[2:])
	case "read":
		read(os.Args[2:])
	default:
		fmt.Fprintln(os.Stderr, "usage: coldtree gen|read [flags]")
		os.Exit(2)
	}
}

func parseSize(s string) int64 {
	mult := int64(1)
	switch {
	case strings.HasSuffix(s, "G"):
		mult, s = 1<<30, strings.TrimSuffix(s, "G")
	case strings.HasSuffix(s, "M"):
		mult, s = 1<<20, strings.TrimSuffix(s, "M")
	case strings.HasSuffix(s, "K"):
		mult, s = 1<<10, strings.TrimSuffix(s, "K")
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		fmt.Fprintln(os.Stderr, "bad size:", s)
		os.Exit(2)
	}
	return int64(v * float64(mult))
}

// sizeMix draws one file size: 70 % from 1 to 256 KiB, 25 % from 256 KiB to
// 8 MiB, 5 % from 8 to 64 MiB, each log-uniform.
func sizeMix(r *rand.Rand) int64 {
	logUniform := func(lo, hi float64) int64 {
		return int64(math.Exp(math.Log(lo) + r.Float64()*(math.Log(hi)-math.Log(lo))))
	}
	switch p := r.Float64(); {
	case p < 0.70:
		return logUniform(1<<10, 256<<10)
	case p < 0.95:
		return logUniform(256<<10, 8<<20)
	default:
		return logUniform(8<<20, 64<<20)
	}
}

func gen(args []string) {
	fs := flag.NewFlagSet("gen", flag.ExitOnError)
	dir := fs.String("dir", "", "where to write the tree")
	files := fs.Int("files", 5000, "how many files")
	total := fs.String("total", "2G", "about how many bytes in all (sizes are scaled to it)")
	seed := fs.Uint64("seed", 1, "seed")
	_ = fs.Parse(args)
	if *dir == "" {
		fmt.Fprintln(os.Stderr, "gen: -dir is required")
		os.Exit(2)
	}
	r := rand.New(rand.NewPCG(*seed, 0x6b6462656e6368)) // #nosec G404 -- seeded on purpose: one seed, one tree
	sizes := make([]int64, *files)
	var sum int64
	for i := range sizes {
		sizes[i] = sizeMix(r)
		sum += sizes[i]
	}
	scale := float64(parseSize(*total)) / float64(sum)
	// Folders: about 40 files each, two or three levels deep.
	folders := max(1, *files/40)
	names := make([]string, folders)
	for i := range names {
		depth := 1 + r.IntN(3)
		parts := make([]string, depth)
		for d := range parts {
			parts[d] = fmt.Sprintf("d%02d", r.IntN(12))
		}
		names[i] = filepath.Join(append(parts, fmt.Sprintf("f%04d", i))...)
	}
	man := make([]entry, 0, *files)
	buf := make([]byte, 1<<20)
	for i, s := range sizes {
		size := max(1, int64(float64(s)*scale))
		rel := filepath.ToSlash(filepath.Join(names[r.IntN(folders)], fmt.Sprintf("file%05d.bin", i)))
		p := filepath.Join(*dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			fail(err)
		}
		f, err := os.Create(p)
		if err != nil {
			fail(err)
		}
		h := xxh3.New()
		w := bufio.NewWriterSize(io.MultiWriter(f, h), 1<<20)
		for left := size; left > 0; {
			n := min(left, int64(len(buf)))
			for j := int64(0); j+8 <= n; j += 8 {
				v := r.Uint64()
				for k := int64(0); k < 8; k++ {
					buf[j+k] = byte(v >> (8 * k))
				}
			}
			for j := n &^ 7; j < n; j++ {
				buf[j] = byte(r.Uint32())
			}
			if _, err := w.Write(buf[:n]); err != nil {
				fail(err)
			}
			left -= n
		}
		if err := w.Flush(); err != nil {
			fail(err)
		}
		if err := f.Close(); err != nil {
			fail(err)
		}
		man = append(man, entry{Path: rel, Size: size, Hash: h.Sum64()})
	}
	sort.Slice(man, func(i, j int) bool { return man[i].Path < man[j].Path })
	out, err := json.Marshal(man)
	if err != nil {
		fail(err)
	}
	mp := filepath.Join(*dir, "coldtree.manifest")
	if err := os.WriteFile(mp, out, 0o644); err != nil {
		fail(err)
	}
	var bytes int64
	for _, e := range man {
		bytes += e.Size
	}
	fmt.Printf(`{"files":%d,"bytes":%d,"folders":%d,"manifest":%q}`+"\n", len(man), bytes, folders, mp)
}

type result struct {
	Mode        string  `json:"mode"`
	Files       int     `json:"files"`
	Bytes       int64   `json:"bytes"`
	Seconds     float64 `json:"seconds"`
	MiBps       float64 `json:"mib_per_s"`
	FilesPerSec float64 `json:"files_per_s"`
	TTFBp50ms   float64 `json:"ttfb_p50_ms"`
	TTFBp90ms   float64 `json:"ttfb_p90_ms"`
	TTFBp99ms   float64 `json:"ttfb_p99_ms"`
	Bad         int     `json:"bad"`
	FirstBad    string  `json:"first_bad,omitempty"`
}

func read(args []string) {
	fs := flag.NewFlagSet("read", flag.ExitOnError)
	root := fs.String("root", "", "the mount the tree shows in")
	manifest := fs.String("manifest", "", "coldtree.manifest from gen")
	mode := fs.String("mode", "walk", "walk (folder order) or random")
	limit := fs.Int("limit", 0, "read at most this many files (0: all)")
	seed := fs.Uint64("seed", 2, "seed for random order")
	perFile := fs.Bool("per-file", false, "also print one JSON line per file")
	_ = fs.Parse(args)
	raw, err := os.ReadFile(*manifest)
	if err != nil {
		fail(err)
	}
	var man []entry
	if err := json.Unmarshal(raw, &man); err != nil {
		fail(err)
	}
	if *mode == "random" {
		r := rand.New(rand.NewPCG(*seed, 0x72616e646f6d)) // #nosec G404 -- seeded on purpose: one seed, one order
		r.Shuffle(len(man), func(i, j int) { man[i], man[j] = man[j], man[i] })
	}
	if *limit > 0 && *limit < len(man) {
		man = man[:*limit]
	}
	buf := make([]byte, 1<<20)
	ttfb := make([]float64, 0, len(man))
	res := result{Mode: *mode}
	start := time.Now()
	for _, e := range man {
		t0 := time.Now()
		f, err := os.Open(filepath.Join(*root, filepath.FromSlash(e.Path)))
		if err != nil {
			res.bad(e.Path, err.Error())
			continue
		}
		h := xxh3.New()
		var n int64
		first := true
		for {
			k, rerr := f.Read(buf)
			if first {
				ttfb = append(ttfb, float64(time.Since(t0).Microseconds())/1000)
				first = false
			}
			if k > 0 {
				_, _ = h.Write(buf[:k])
				n += int64(k)
			}
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				res.bad(e.Path, rerr.Error())
				break
			}
		}
		_ = f.Close()
		if n != e.Size || h.Sum64() != e.Hash {
			res.bad(e.Path, fmt.Sprintf("size %d want %d or hash differs", n, e.Size))
		}
		if *perFile {
			el := time.Since(t0).Seconds()
			fmt.Printf(`{"file":%q,"bytes":%d,"seconds":%.3f,"mib_per_s":%.2f}`+"\n", e.Path, n, el, float64(n)/(1<<20)/el)
		}
		res.Files++
		res.Bytes += n
	}
	res.Seconds = time.Since(start).Seconds()
	res.MiBps = float64(res.Bytes) / (1 << 20) / res.Seconds
	res.FilesPerSec = float64(res.Files) / res.Seconds
	sort.Float64s(ttfb)
	pct := func(p float64) float64 {
		if len(ttfb) == 0 {
			return 0
		}
		return ttfb[min(len(ttfb)-1, int(p*float64(len(ttfb))))]
	}
	res.TTFBp50ms, res.TTFBp90ms, res.TTFBp99ms = pct(0.50), pct(0.90), pct(0.99)
	out, _ := json.Marshal(res)
	fmt.Println(string(out))
}

func (r *result) bad(path, why string) {
	r.Bad++
	if r.FirstBad == "" {
		r.FirstBad = path + ": " + why
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "coldtree:", err)
	os.Exit(1)
}
