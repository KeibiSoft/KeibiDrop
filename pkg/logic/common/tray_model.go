// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"fmt"
	"strings"
)

// TrayModel is what a tray or menu-bar icon shows. The engine words it once for
// every surface: "Alice is sending 3 files (2.1 GB)" with Accept and Decline,
// then the progress.
type TrayModel struct {
	// Status is the link in a few words (SessionState's text).
	Status string `json:"status"`
	// Activity is the speed while bytes move, "" otherwise.
	Activity string `json:"activity,omitempty"`
	// Offer is the incoming send, nil when there is none or it is done.
	Offer *TrayOffer `json:"offer,omitempty"`
	// Requests are the devices waiting for an answer, each with both devices'
	// four words: a pairing answer needs the words on screen.
	Requests []TrayRequest `json:"requests,omitempty"`
}

// TrayOffer is an incoming send from a paired friend.
type TrayOffer struct {
	ID   string `json:"id"`
	Line string `json:"line"`
	// Waiting is true until the person accepts: Accept and Decline apply.
	Waiting bool `json:"waiting"`
}

// TrayRequest is one device waiting for an answer.
type TrayRequest struct {
	Fingerprint string `json:"fingerprint"`
	Line        string `json:"line"`
	// TheirWords are the asking device's four words, OwnWords this device's:
	// the person compares them with the other screen before answering.
	TheirWords string `json:"their_words,omitempty"`
	OwnWords   string `json:"own_words,omitempty"`
}

// TrayModel returns the tray's lines from the engine's own state.
func (kd *KeibiDrop) TrayModel() TrayModel {
	st := kd.SessionState()
	sent, recv := kd.averageThroughput()
	m := TrayModel{Status: trayStatus(st), Activity: trayActivity(recv, sent)}
	if o := kd.Offer(); o != nil {
		m.Offer = trayOffer(o)
	}
	for _, r := range kd.Requests() {
		m.Requests = append(m.Requests, trayRequest(r))
	}
	return m
}

// trayStatus is the engine's text for the link, or words for its state.
func trayStatus(st SessionState) string {
	if t := strings.TrimSpace(st.Text); t != "" {
		return t
	}
	switch st.State {
	case "connected":
		return "Connected"
	case "waiting_for_peer":
		return "Waiting for your friend"
	case "reconnecting":
		return "Reconnecting..."
	case "mount_gone", "mount_failed":
		return "The Teleport folder is not available"
	}
	return "Not connected"
}

// trayMinBps is the slowest speed the tray shows. An idle link carries about 70
// to 170 B/s of heartbeats, which is no transfer.
const trayMinBps = 4000

// trayAckShare: a direction under 1/trayAckShare of the other carries the
// other's acknowledgements and requests, not files of its own. A 3 GiB pull
// showed "sending 5 kB/s" beside the speed it received at.
const trayAckShare = 50

// trayActivity is the speed in each direction that moves files: from
// trayMinBps up, and not the acknowledgements of the other direction.
func trayActivity(recvBps, sentBps uint64) string {
	r, s := recvBps, sentBps
	if r < trayMinBps || r*trayAckShare < s {
		recvBps = 0
	}
	if s < trayMinBps || s*trayAckShare < r {
		sentBps = 0
	}
	var parts []string
	if recvBps > 0 {
		parts = append(parts, "Receiving "+trayBytes(int64(min(recvBps, 1<<62)))+"/s") // #nosec G115 -- bounded above
	}
	if sentBps > 0 {
		verb := "Sending "
		if len(parts) > 0 {
			verb = "sending "
		}
		parts = append(parts, verb+trayBytes(int64(min(sentBps, 1<<62)))+"/s") // #nosec G115 -- bounded above
	}
	return strings.Join(parts, ", ")
}

// trayOffer words an incoming send: who sends how much while it waits, then
// how far the pull is. A finished send is not shown.
func trayOffer(o *TransferOffer) *TrayOffer {
	if o == nil || o.Done {
		return nil
	}
	who := strings.TrimSpace(o.FromName)
	if who == "" {
		who = "Your friend"
	}
	if !o.Accepted {
		files := "files"
		if o.Count == 1 {
			files = "file"
		}
		line := fmt.Sprintf("%s is sending %d %s", who, o.Count, files)
		if o.Bytes > 0 {
			line += " (" + trayBytes(o.Bytes) + ")"
		}
		return &TrayOffer{ID: o.ID, Line: line, Waiting: true}
	}
	if o.Count == 1 {
		return &TrayOffer{ID: o.ID, Line: "Receiving a file from " + who}
	}
	return &TrayOffer{ID: o.ID, Line: fmt.Sprintf("Receiving %d of %d files from %s", len(o.Saved), o.Count, who)}
}

// trayRequest names the device that asks and what it asks for.
func trayRequest(r Request) TrayRequest {
	who := strings.TrimSpace(r.Name)
	// With no name known the engine names a device by its four words, and the
	// words follow on their own line: name the kind of device instead.
	if who == "" || who == strings.TrimSpace(r.SafetyWords) {
		who = "A device"
		if r.Source == requestFromLAN {
			who = "A nearby device"
		}
	}
	line := who + " wants to connect"
	if r.Files != nil && r.Files.Count > 0 {
		files := "files"
		if r.Files.Count == 1 {
			files = "file"
		}
		line = fmt.Sprintf("%s wants to send %d %s", who, r.Files.Count, files)
	}
	return TrayRequest{Fingerprint: r.Fingerprint, Line: line, TheirWords: r.SafetyWords, OwnWords: r.OwnSafetyWords}
}

// trayBytes is n bytes in the decimal units a file manager shows, as the
// desktop's own labels write them: 900 B, 850 kB, 12.3 MB, 2.1 GB.
func trayBytes(n int64) string {
	if n < 0 {
		n = 0
	}
	switch {
	case n < 1000:
		return fmt.Sprintf("%d B", n)
	case n < 1_000_000:
		return fmt.Sprintf("%d kB", n/1000)
	case n < 1_000_000_000:
		return fmt.Sprintf("%.1f MB", float64(n)/1e6)
	case n < 1_000_000_000_000:
		return fmt.Sprintf("%.1f GB", float64(n)/1e9)
	}
	return fmt.Sprintf("%.1f TB", float64(n)/1e12)
}
