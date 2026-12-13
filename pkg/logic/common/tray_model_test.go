// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"fmt"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
)

// The status line is the engine's own words for the link; a state without
// words still reads as something a person understands.
func TestTrayStatus_TheEnginesWordsFirst(t *testing.T) {
	type c struct{ state, text, want string }
	testkit.RunTable(t, []c{
		{"connected", "Connected to Bob over the bridge", "Connected to Bob over the bridge"},
		{"connected", "", "Connected"},
		{"waiting_for_peer", "", "Waiting for your friend"},
		{"reconnecting", "", "Reconnecting..."},
		{"gave_up", "", "Not connected"},
		{"idle", "", "Not connected"},
		{"", "", "Not connected"},
		{"mount_failed", "", "The Teleport folder is not available"},
	}, func(x c) string { return x.state + "/" + x.text }, func(t *testing.T, x c) error {
		if got := trayStatus(SessionState{State: x.state, Text: x.text}); got != x.want {
			return fmt.Errorf("trayStatus(%q, %q) = %q, want %q", x.state, x.text, got, x.want)
		}
		return nil
	})
}

// Speeds show only while files move, in the units a file manager uses; the
// heartbeats of an idle link are not a speed.
func TestTrayActivity_OnlyWhileBytesMove(t *testing.T) {
	type c struct {
		recv, sent uint64
		want       string
	}
	testkit.RunTable(t, []c{
		{0, 0, ""},
		{167, 66, ""},
		{12_300_000, 150, "Receiving 12.3 MB/s"},
		{12_300_000, 0, "Receiving 12.3 MB/s"},
		{0, 4_000_000, "Sending 4.0 MB/s"},
		{40_000_000, 900_000_000, "Receiving 40.0 MB/s, sending 900.0 MB/s"},
		// A direction under 1/50 of the other is its acknowledgements: a
		// 3 GiB pull showed "sending 5 kB/s" beside what it received.
		{800_000_000, 5_000, "Receiving 800.0 MB/s"},
		{5_000, 800_000_000, "Sending 800.0 MB/s"},
		{850_000, 2_100_000_000, "Sending 2.1 GB/s"},
	}, func(x c) string { return fmt.Sprintf("%d/%d", x.recv, x.sent) }, func(t *testing.T, x c) error {
		if got := trayActivity(x.recv, x.sent); got != x.want {
			return fmt.Errorf("trayActivity(%d, %d) = %q, want %q", x.recv, x.sent, got, x.want)
		}
		return nil
	})
}

// An incoming send names who sends and how much ("Alice is sending 3 files
// (2.1 GB)") with Accept and Decline while it waits, then shows progress; a
// finished send leaves the menu.
func TestTrayOffer_WaitingThenProgress(t *testing.T) {
	type c struct {
		name string
		o    TransferOffer
		want *TrayOffer
	}
	saved2 := map[string]string{"a": "/in/a", "b": "/in/b"}
	testkit.RunTable(t, []c{
		{"waiting", TransferOffer{ID: "o1", FromName: "Alice", Count: 3, Bytes: 2_100_000_000},
			&TrayOffer{ID: "o1", Line: "Alice is sending 3 files (2.1 GB)", Waiting: true}},
		{"one file, no name", TransferOffer{ID: "o2", Count: 1, Bytes: 900},
			&TrayOffer{ID: "o2", Line: "Your friend is sending 1 file (900 B)", Waiting: true}},
		{"size unknown", TransferOffer{ID: "o6", FromName: "Bob", Count: 2},
			&TrayOffer{ID: "o6", Line: "Bob is sending 2 files", Waiting: true}},
		{"pulling", TransferOffer{ID: "o3", FromName: "Bob", Count: 3, Accepted: true, Saved: saved2},
			&TrayOffer{ID: "o3", Line: "Receiving 2 of 3 files from Bob"}},
		{"pulling one", TransferOffer{ID: "o4", FromName: "Bob", Count: 1, Accepted: true},
			&TrayOffer{ID: "o4", Line: "Receiving a file from Bob"}},
		{"done", TransferOffer{ID: "o5", FromName: "Bob", Count: 1, Accepted: true, Done: true}, nil},
	}, func(x c) string { return x.name }, func(t *testing.T, x c) error {
		got := trayOffer(&x.o)
		if (got == nil) != (x.want == nil) || (got != nil && *got != *x.want) {
			return fmt.Errorf("trayOffer = %+v, want %+v", got, x.want)
		}
		return nil
	})
}

// A request names who asks and what for, and carries both devices' four words,
// so the tray answers it only with the words on screen.
func TestTrayRequest_NamesWhoAndWhat(t *testing.T) {
	type c struct {
		name string
		r    Request
		want string
	}
	testkit.RunTable(t, []c{
		{"named", Request{Fingerprint: "f1", Name: "Laptop"}, "Laptop wants to connect"},
		{"unnamed", Request{Fingerprint: "f2"}, "A device wants to connect"},
		{"unnamed, on the LAN", Request{Fingerprint: "f6", Source: requestFromLAN}, "A nearby device wants to connect"},
		{"with files", Request{Fingerprint: "f3", Name: "Bob", Files: &KnockFiles{Count: 2}}, "Bob wants to send 2 files"},
	}, func(x c) string { return x.name }, func(t *testing.T, x c) error {
		if got := trayRequest(x.r); got != (TrayRequest{Fingerprint: x.r.Fingerprint, Line: x.want}) {
			return fmt.Errorf("trayRequest = %+v, want line %q", got, x.want)
		}
		return nil
	})
	words := trayRequest(Request{Fingerprint: "f4", Name: "Laptop", SafetyWords: "apple river stone lamp", OwnSafetyWords: "cloud tiger mint road"})
	if words.TheirWords != "apple river stone lamp" || words.OwnWords != "cloud tiger mint road" {
		t.Fatalf("both devices' words travel with the request: %+v", words)
	}
	// With no name known, the engine's name for a device is its four words,
	// which follow on their own line: the first line does not repeat them.
	only := trayRequest(Request{Fingerprint: "f5", Name: "color net grave crash", SafetyWords: "color net grave crash", Source: requestFromKnock})
	if only.Line != "A device wants to connect" || only.TheirWords != "color net grave crash" {
		t.Fatalf("a device named only by its words: %+v", only)
	}
}

// The model puts it together from the engine's own state.
func TestTrayModel_FromTheEnginesState(t *testing.T) {
	kd := newBareKD()
	kd.offer = &TransferOffer{ID: "o1", FromName: "Alice", Count: 3, Bytes: 2_100_000_000}
	m := kd.TrayModel()
	if m.Status != "Not connected" {
		t.Fatalf("status %q", m.Status)
	}
	if m.Offer == nil || m.Offer.Line != "Alice is sending 3 files (2.1 GB)" || !m.Offer.Waiting {
		t.Fatalf("offer %+v", m.Offer)
	}
}

// The tray's speed is the mean over the last tpWindow, so a pull that moves
// in bursts reads as one steady figure instead of jumping to zero and back.
func TestWindowRates_TheMeanOverTheWindow(t *testing.T) {
	t0 := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	at := func(sec int, recv uint64) tpSample {
		return tpSample{at: t0.Add(time.Duration(sec) * time.Second), recv: recv}
	}
	type c struct {
		name string
		hist []tpSample
		want uint64
	}
	testkit.RunTable(t, []c{
		{"no sample yet", nil, 0},
		{"one sample", []tpSample{at(0, 0)}, 0},
		{"steady 10 MB/s", []tpSample{at(0, 0), at(1, 10e6), at(2, 20e6), at(3, 30e6), at(4, 40e6), at(5, 50e6), at(6, 60e6)}, 10e6},
		// 10 MB in one second, then nothing: the last second alone reads 0,
		// the five seconds read 2 MB/s.
		{"a burst", []tpSample{at(0, 0), at(1, 0), at(2, 10e6), at(3, 10e6), at(4, 10e6), at(5, 10e6)}, 2e6},
		{"samples older than the window are left out", []tpSample{at(0, 0), at(10, 100e6), at(11, 100e6), at(15, 100e6)}, 0},
	}, func(x c) string { return x.name }, func(t *testing.T, x c) error {
		if _, got := windowRates(x.hist, tpWindow); got != x.want {
			return fmt.Errorf("windowRates = %d, want %d", got, x.want)
		}
		return nil
	})
}

// keepSample keeps 2*tpWindow of samples and starts again when a counter goes
// back, as it does for a new session.
func TestKeepSample_BoundedAndRestartsOnANewSession(t *testing.T) {
	t0 := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	var h []tpSample
	for i := 0; i < 30; i++ {
		h = keepSample(h, tpSample{at: t0.Add(time.Duration(i) * time.Second), recv: uint64(i) * 1000})
	}
	if got := h[len(h)-1].at.Sub(h[0].at); got > 2*tpWindow {
		t.Fatalf("history spans %s, want at most %s", got, 2*tpWindow)
	}
	h = keepSample(h, tpSample{at: t0.Add(31 * time.Second), recv: 5})
	if len(h) != 1 || h[0].recv != 5 {
		t.Fatalf("a counter that went back must start the history again, got %+v", h)
	}
}

// The tray reads the mean, not the last second: with the last second idle
// after a burst, the line still shows the burst's share of the window.
func TestTrayModel_ShowsTheMeanSpeed(t *testing.T) {
	kd := newBareKD()
	t0 := time.Now()
	for i := 0; i <= 5; i++ {
		recv := uint64(10e6)
		if i < 2 {
			recv = 0
		}
		kd.tpHist = append(kd.tpHist, tpSample{at: t0.Add(time.Duration(i-5) * time.Second), recv: recv})
	}
	// A sample taken "now", so throughput keeps its last (idle) second and
	// takes no new one while the model is built.
	kd.tpAt, kd.tpRecv, kd.tpRateRecv = t0.Add(time.Hour), 10e6, 0
	if got := kd.TrayModel().Activity; got != "Receiving 2.0 MB/s" {
		t.Fatalf("activity %q, want the mean over the window", got)
	}
}
