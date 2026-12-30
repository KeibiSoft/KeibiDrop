// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.
//
// ABOUTME: The governor: per-platform CPU budgets, the rate, CPU and latency
// ABOUTME: guards, and the counters. The codec runs only when it is neither
// ABOUTME: the bottleneck, a latency tax nor a drain.

package codec

import (
	"math"
	"os"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// Kind says what a frame is part of. The latency guard holds probes only: a
// reader waits on a probe byte by byte, nobody waits on a read-ahead block,
// a StreamFile message or a batch frame.
type Kind uint8

const (
	KindProbe  Kind = iota // a Read a reader waits on (filesystem.ProbeFetch or less)
	KindBlock              // a read-ahead block (filesystem.ReadAheadBlock)
	KindStream             // a StreamFile message
	KindBatch              // a ReadBatch frame
)

// Power is the host's power state, read every powerEvery by the platform's
// reader (power_*.go). Mains when unreadable.
type Power int8

const (
	PowerMains Power = iota
	PowerBattery
)

func (p Power) String() string {
	if p == PowerBattery {
		return "battery"
	}
	return "mains"
}

// The budgets, in cores: 1 is one core busy for a whole second.
const (
	// BudgetMains is a desktop, a NAS or a headless kd on mains: one core.
	BudgetMains = 1.0
	// BudgetBattery is a desktop on battery: half a core, and raw frames
	// when the raw link is above BatteryRawAbove (an energy rule).
	BudgetBattery   = 0.5
	BatteryRawAbove = 50_000_000 // bytes per second of raw link
	// BudgetPhone is what the sender spends on frames for a peer of kind
	// "phone": a quarter core. Decode costs a third of encode per byte, so a
	// slower phone core stays near a quarter core.
	BudgetPhone = 0.25
	// A host gets min(BudgetMains, half its logical CPUs), so the codec never
	// takes the whole machine. BudgetEnv sets the host budget in cores:
	// KD_COMPRESSION_BUDGET=2 allows two.
	BudgetEnv = "KD_COMPRESSION_BUDGET"
)

const (
	// sampleEvery is the window of the CPU guard: codec time counted per call
	// over the last second against the budget; the process clock once a
	// second as the backstop.
	sampleEvery = time.Second
	// powerEvery is how often the power state is read; it changes slowly and
	// the macOS reader runs a tool.
	powerEvery = 30 * time.Second
	// Exploration: a packing sender sees only its packed bytes, so it cannot
	// see a faster raw link. After exploreEvery codec-bound windows with the
	// sampler fed, exploreWindows raw windows let the rate guard decide.
	boundShare     = 0.5
	outsideBound   = 0.5
	exploreEvery   = 4
	exploreWindows = 2
	rawFloor       = 1 << 20 // bytes per second: below it an observation is control traffic, not the link
	// decodeOverEncode is the floor of decode over encode speed on one host
	// (3.3x to 4.3x). The latency guard charges a probe's decode at the
	// receiver with it.
	decodeOverEncode = 3.0
	// peakHalfLife: the sampler reports last second's traffic, not capacity, so
	// the guards read the peak rate, halved every peakHalfLife without a higher
	// one. A changed link is relearned within minutes.
	peakHalfLife = time.Minute
)

// Governor holds the budgets and the counters of one process. Every method
// is safe for concurrent use; Encode is called by one goroutine per stream.
type Governor struct {
	host     float64 // the host's budget on mains, in cores
	backstop float64 // the process share above which the codec steps aside
	cpus     int
	now      func() time.Time
	cpu      func() (time.Duration, bool)
	power    func() Power
	// inlinePower reads the power state on the calling goroutine (tests);
	// the process governor reads it in a goroutine of its own.
	inlinePower bool

	encNanos, decNanos                                  atomic.Int64
	encBytes, wireBytes                                 atomic.Uint64
	framesPacked, framesRaw, framesZero, framesGuardRaw atomic.Uint64
	decFrames, decBytes                                 atomic.Uint64
	codecShare, procShare                               atomic.Uint64 // float64 bits, last window
	over, explore                                       atomic.Bool
	link                                                ewma          // bytes per second this process sends, the last seconds
	peakBps                                             atomic.Uint64 // the highest rate seen, decayed; see peakHalfLife
	peakAt                                              atomic.Int64
	packedAtObserve                                     atomic.Uint64 // frames packed as of the last ObserveLink
	rawLinkAt                                           atomic.Int64  // unix nanos of the last link rate measured with no packed frame
	observeAt                                           atomic.Int64  // unix nanos of the last ObserveLink: exploration needs a live sampler
	outside                                             ewma          // the streams' share of time outside the codec, from the packers
	priorRate, priorRatio                               ewma          // what every file so far taught
	powerState                                          atomic.Int32
	powerAt                                             atomic.Int64
	powerBusy                                           atomic.Bool
	sampleAt                                            atomic.Int64 // unix nanos of the last sample, 0 before one

	sampleMu      sync.Mutex // the sampler's own state below
	codecAtSample int64
	cpuAtSample   time.Duration
	cpuKnown      bool
	sinceExplore  int
	exploreLeft   int
}

// governorConfig is what a governor is built from; tests inject the clocks.
type governorConfig struct {
	cpus        int
	budget      float64 // 0 derives it from cpus
	now         func() time.Time
	cpu         func() (time.Duration, bool)
	power       func() Power
	inlinePower bool
}

func newGovernor(c governorConfig) *Governor {
	if c.cpus <= 0 {
		c.cpus = runtime.NumCPU()
	}
	if c.now == nil {
		c.now = codecClock()
	}
	if c.cpu == nil {
		c.cpu = processCPU
	}
	if c.power == nil {
		c.power = readPower
	}
	host := c.budget
	if host <= 0 {
		host = min(BudgetMains, float64(c.cpus)/2)
	}
	return &Governor{
		host:        host,
		backstop:    max(host, float64(c.cpus)/2),
		cpus:        c.cpus,
		now:         c.now,
		cpu:         c.cpu,
		power:       c.power,
		inlinePower: c.inlinePower,
	}
}

var (
	defaultOnce sync.Once
	defaultGov  *Governor
)

// Default is the process governor: the real clocks, the host's logical CPUs
// and power reader, the budget from BudgetEnv when it is set.
// NewPinnedGovernor returns a governor that packs every frame worth packing,
// whatever the host is doing: its clock stands still, it reads no process
// clock and it always sees mains power, so no CPU, power or link guard ever
// holds a frame. Tests and tools that must produce packed frames use it. A
// session uses Default, whose guards follow the machine: under the race
// detector, after a few large encodes, Default's CPU guard sent a test's
// fixture frames raw (experiments/2026-12-06-codec-race-order).
func NewPinnedGovernor() *Governor {
	still := time.Unix(0, 0)
	return newGovernor(governorConfig{
		cpus:        1,
		budget:      1e9, // cores: no share ever reaches it
		now:         func() time.Time { return still },
		cpu:         func() (time.Duration, bool) { return 0, false },
		power:       func() Power { return PowerMains },
		inlinePower: true,
	})
}

func Default() *Governor {
	defaultOnce.Do(func() {
		var c governorConfig
		if v, err := strconv.ParseFloat(os.Getenv(BudgetEnv), 64); err == nil && v > 0 {
			c.budget = v
		}
		defaultGov = newGovernor(c)
	})
	return defaultGov
}

// HostBudget is the budget on mains, in cores.
func (g *Governor) HostBudget() float64 { return g.host }

// ObserveLink feeds the rate this process sends at, in bytes per second over
// the last second. A zero resets the average: an idle link tells no speed.
func (g *Governor) ObserveLink(bytesPerSec uint64) {
	now := g.now().UnixNano()
	previous := g.observeAt.Swap(now)
	packed := g.framesPacked.Load()
	if bytesPerSec == 0 {
		g.link.reset()
	} else {
		g.link.add(float64(bytesPerSec))
		// A rate above the floor, with no frame packed since the previous
		// observation, measured the raw link; a heartbeat's trickle did not.
		if previous != 0 && bytesPerSec >= rawFloor && g.packedAtObserve.Load() == packed {
			g.rawLinkAt.Store(now)
		}
	}
	g.packedAtObserve.Store(packed)
	peak := g.peakBps.Load()
	switch {
	case bytesPerSec > peak:
		g.peakBps.Store(bytesPerSec)
		g.peakAt.Store(now)
	case peak > 0 && now-g.peakAt.Load() >= int64(peakHalfLife):
		g.peakBps.Store(peak / 2)
		g.peakAt.Store(now)
	}
}

// linkRate is what the guards read as the raw link: the higher of the recent
// average and the decayed peak; known once either is.
func (g *Governor) linkRate() (float64, bool) {
	avg, known := g.link.get()
	peak := float64(g.peakBps.Load())
	if peak > avg {
		avg = peak
	}
	return avg, known || peak > 0
}

// Encode is the one call a handler makes per frame: the guards, then the
// codec, timed with two monotonic reads. A frame the guards hold back is sent
// raw and teaches the memo nothing.
func (g *Governor) Encode(dst, src []byte, p Policy, m *Memo, kind Kind) (Frame, error) {
	n := len(src)
	if n > MaxFrame {
		return Frame{}, ErrFrameTooLong
	}
	raw := Frame{Codec: Raw, RawSize: uint32(n), Data: src}
	if n == 0 || p.Peer == 0 {
		return raw, nil // the raw path costs nothing: no clock, no count
	}
	g.sample()
	// A run of zeros is length only on the wire and costs one scan that stops
	// at the first non-zero word; no guard holds it back.
	if p.Peer.Has(Zero) {
		t0 := g.now()
		zero := allZero(src)
		g.encNanos.Add(int64(g.now().Sub(t0)))
		if zero {
			g.encBytes.Add(uint64(n))
			g.framesZero.Add(1)
			return Frame{Codec: Zero, RawSize: uint32(n)}, nil
		}
	}
	g.encBytes.Add(uint64(n))
	if m.Raw() { // parked by the sniff or the raw run: no attempt
		g.framesRaw.Add(1)
		g.wireBytes.Add(uint64(n))
		return raw, nil
	}
	if g.hold(p, m, kind) {
		g.framesGuardRaw.Add(1)
		g.wireBytes.Add(uint64(n))
		return raw, nil
	}
	t0 := g.now()
	f, err := Encode(dst, src, p, m)
	d := g.now().Sub(t0)
	g.encNanos.Add(int64(d))
	if err != nil {
		return f, err
	}
	packed := len(f.Data)
	g.wireBytes.Add(uint64(packed))
	if f.Codec == Raw {
		g.framesRaw.Add(1)
	} else {
		g.framesPacked.Add(1)
	}
	m.learn(n, packed, d)
	if d > 0 {
		g.priorRate.add(float64(n) / d.Seconds())
		g.priorRatio.add(float64(packed) / float64(n))
	}
	return f, nil
}

// hold applies the guards to one frame and reports whether it stays raw.
func (g *Governor) hold(p Policy, m *Memo, kind Kind) bool {
	budget := g.budgetFor(p)
	// The CPU guard: the codec's own time over the last window against the
	// budget this frame is under; the backstop and the exploration verdict
	// of the window.
	if g.share() > budget || g.over.Load() || g.explore.Load() {
		return true
	}
	link, linkKnown := g.linkRate()
	if linkKnown && g.powerNow() == PowerBattery && link > BatteryRawAbove {
		return true
	}
	encRate, ratio, known := m.Rate()
	if !known {
		// A held frame teaches nothing, so a prior that says raw would hold
		// every later file. A file's first non-probe frame is tried instead;
		// a probe follows the prior, as a person waits on it.
		if kind != KindProbe && m.trial() {
			return false
		}
		encRate, known = g.priorRate.get()
		ratio, _ = g.priorRatio.get()
		// An attempt the clock read as zero time still taught the file its
		// ratio; only the encode rate comes from the prior then.
		if own, taught := m.ownRatio(); taught {
			ratio = own
		}
	}
	if !known || !linkKnown {
		return false // nothing says raw is faster: pack, and learn
	}
	ratio = max(ratio, 1e-3)
	// The rate guard: what the budgeted encoder and the link deliver together,
	// against the raw link.
	if min(budget*encRate, link/ratio) <= link {
		return true
	}
	// The latency guard, probes only: encode, packed transfer and decode at
	// decodeOverEncode must beat the raw transfer on the measured link.
	if kind == KindProbe && link >= (1-ratio)*encRate*decodeOverEncode/(decodeOverEncode+1) {
		return true
	}
	return false
}

// budgetFor is the budget one frame is under: the host's, halved on battery,
// a quarter core for a phone.
func (g *Governor) budgetFor(p Policy) float64 {
	b := g.hostBudget()
	if p.Phone {
		b = min(b, BudgetPhone)
	}
	return b
}

func (g *Governor) hostBudget() float64 {
	if g.powerNow() == PowerBattery {
		return min(g.host, BudgetBattery)
	}
	return g.host
}

func (g *Governor) share() float64 { return math.Float64frombits(g.codecShare.Load()) }

func (g *Governor) powerNow() Power { return Power(g.powerState.Load()) }

// sample closes the window once sampleEvery has passed: the codec's share of
// one core from its own count, the process share from the process clock as
// the backstop, and the exploration verdict. The first call only seeds.
func (g *Governor) sample() {
	now := g.now()
	nowN := now.UnixNano()
	last := g.sampleAt.Load()
	if last != 0 && nowN-last < int64(sampleEvery) {
		return
	}
	if !g.sampleMu.TryLock() {
		return
	}
	defer g.sampleMu.Unlock()
	last = g.sampleAt.Load()
	if last != 0 && nowN-last < int64(sampleEvery) {
		return
	}
	codec := g.encNanos.Load() + g.decNanos.Load()
	cpu, cpuOK := g.cpu()
	if last != 0 {
		elapsed := float64(nowN - last)
		share := float64(codec-g.codecAtSample) / elapsed
		g.codecShare.Store(math.Float64bits(share))
		over := false
		if cpuOK && g.cpuKnown {
			proc := float64(cpu-g.cpuAtSample) / elapsed
			g.procShare.Store(math.Float64bits(proc))
			over = proc > g.backstop
		}
		g.over.Store(over)
		explore := false
		outside, outsideKnown := g.outside.get()
		rawAt := g.rawLinkAt.Load()
		switch {
		case g.exploreLeft > 0: // the raw windows of one exploration
			g.exploreLeft--
			explore = true
		case !over && share >= boundShare*g.hostBudget() && (!outsideKnown || outside < outsideBound):
			g.sinceExplore++
			observed := g.observeAt.Load()
			live := observed != 0 && nowN-observed < 3*int64(sampleEvery) // someone reads the link
			if live && g.sinceExplore >= exploreEvery && (rawAt == 0 || nowN-rawAt >= int64(peakHalfLife)) {
				explore = true
				g.exploreLeft = exploreWindows - 1
				g.sinceExplore = 0
			}
		default:
			g.sinceExplore = 0
		}
		g.explore.Store(explore)
	}
	g.codecAtSample = codec
	g.cpuAtSample, g.cpuKnown = cpu, cpuOK
	g.sampleAt.Store(nowN)
	g.refreshPower(nowN)
}

// refreshPower reads the power state once per powerEvery, off the encode
// path: the first read lands for the next window.
func (g *Governor) refreshPower(nowN int64) {
	at := g.powerAt.Load()
	if at != 0 && nowN-at < int64(powerEvery) {
		return
	}
	if !g.powerBusy.CompareAndSwap(false, true) {
		return
	}
	g.powerAt.Store(nowN)
	read := func() {
		g.powerState.Store(int32(g.power()))
		g.powerBusy.Store(false)
	}
	if g.inlinePower {
		read()
		return
	}
	go read()
}

// noteStream is what a packer reports per message: its stream's time outside
// the codec (disk read, Send) against the time inside. A stream blocked on a
// saturated link spends most of it outside.
func (g *Governor) noteStream(outside, inside time.Duration) {
	if total := outside + inside; total > 0 {
		g.outside.add(float64(outside) / float64(total))
	}
}

// Decode is the one call a receiver makes per frame, timed for the counters.
// A raw frame costs no clock.
func (g *Governor) Decode(dst []byte, f Frame) ([]byte, error) {
	if f.Codec == Raw {
		return Decode(dst, f)
	}
	t0 := g.now()
	out, err := Decode(dst, f)
	g.decNanos.Add(int64(g.now().Sub(t0)))
	if err == nil {
		g.decFrames.Add(1)
		g.decBytes.Add(uint64(len(out)))
	}
	return out, err
}

// Stats is a reading of the counters, for kd status and the proofs.
type Stats struct {
	Budget      float64 `json:"budget_cores"` // the host's budget on mains
	Power       string  `json:"power"`
	CodecShare  float64 `json:"codec_share"`   // of one core, the last window
	ProcShare   float64 `json:"process_share"` // of one core, the last window, 0 without a process clock
	LinkBps     uint64  `json:"link_bps"`      // what this process sends, 0 when unknown
	EncodeNanos int64   `json:"encode_ns"`
	DecodeNanos int64   `json:"decode_ns"`
	// EncodeBytes is what the encoder was handed, WireBytes what left for it:
	// the payload bytes, without the eight bytes of codec and raw_size a
	// packed frame adds.
	EncodeBytes  uint64  `json:"encode_bytes"`
	WireBytes    uint64  `json:"wire_bytes"`
	FramesPacked uint64  `json:"frames_packed"`
	FramesRaw    uint64  `json:"frames_raw"`       // raw after an attempt, or parked
	FramesZero   uint64  `json:"frames_zero"`      // zero runs, length only
	FramesGuard  uint64  `json:"frames_guard_raw"` // raw because a guard held them
	DecodeFrames uint64  `json:"decode_frames"`    // packed and zero frames decoded
	DecodeBytes  uint64  `json:"decode_bytes"`
	EncodeRate   float64 `json:"encode_bps"` // what every file so far taught
	Ratio        float64 `json:"ratio"`
}

func (g *Governor) Stats() Stats {
	link, _ := g.linkRate()
	rate, _ := g.priorRate.get()
	ratio, _ := g.priorRatio.get()
	return Stats{
		Budget:       g.host,
		Power:        g.powerNow().String(),
		CodecShare:   g.share(),
		ProcShare:    math.Float64frombits(g.procShare.Load()),
		LinkBps:      uint64(link),
		EncodeNanos:  g.encNanos.Load(),
		DecodeNanos:  g.decNanos.Load(),
		EncodeBytes:  g.encBytes.Load(),
		WireBytes:    g.wireBytes.Load(),
		FramesPacked: g.framesPacked.Load(),
		FramesRaw:    g.framesRaw.Load(),
		FramesZero:   g.framesZero.Load(),
		FramesGuard:  g.framesGuardRaw.Load(),
		DecodeFrames: g.decFrames.Load(),
		DecodeBytes:  g.decBytes.Load(),
		EncodeRate:   rate,
		Ratio:        ratio,
	}
}

func (e *ewma) reset() { e.set.Store(false) }
