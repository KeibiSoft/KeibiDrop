// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

package tests

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// MockRelay is a test-local relay server that implements the KeibiDrop
// relay protocol (register/fetch with bearer-token lookup) and, since
// 0.6.0, /invite, /invite/answer, /knock and the batched /presence.
type MockRelay struct {
	Server *httptest.Server
	mu     sync.RWMutex
	store  map[string]string // lookupToken -> blob JSON
	probe  *bool             // /probe verdict; nil answers 404 like a relay without the endpoint

	invites  map[string]*mockInvite // invite id -> invite
	knocks   map[string]string      // knock token -> blob
	presence map[string]time.Time   // presence token -> last post
	// Hold is how long a long-poll (/invite/answer, /knock) waits for
	// something to return before answering 204. The relay holds 25 s; a
	// test that wants a quick empty answer shortens it.
	Hold time.Duration
	// bridges is what register and fetch answer beside the blob once SetBridges
	// named them: `bridge`, the pick, and `bridges`, the walk list. The engine
	// refuses a loopback bridge, so pkg/logic/common tests the walk itself.
	bridges []string
	// Counters a test reads: knock polls (one per presence tick is the
	// contract), knock posts, invite answers posted.
	knockPolls    atomic.Int64
	knockPosts    atomic.Int64
	inviteAnswers atomic.Int64
	invitePolls   atomic.Int64
	// RefuseAnswers makes the next posts of an invite answer fail with 503.
	RefuseAnswers atomic.Int32
	presenceGets  atomic.Int64
}

// mockInvite is one invite on the relay.
type mockInvite struct {
	blob      string
	answer    string
	delivered bool
	expires   time.Time
}

// NewMockRelay creates and starts a mock relay server.
func NewMockRelay() *MockRelay {
	mr := &MockRelay{
		store:    make(map[string]string),
		invites:  make(map[string]*mockInvite),
		knocks:   make(map[string]string),
		presence: make(map[string]time.Time),
		Hold:     25 * time.Second,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/register", mr.handleRegister)
	mux.HandleFunc("/fetch", mr.handleFetch)
	mux.HandleFunc("/probe", mr.handleProbe)
	mux.HandleFunc("/invite", mr.handleInvite)
	mux.HandleFunc("/invite/answer", mr.handleInviteAnswer)
	mux.HandleFunc("/knock", mr.handleKnock)
	mux.HandleFunc("/presence", mr.handlePresence)
	mr.Server = httptest.NewServer(mux)

	return mr
}

// SetBridges names the relay's pick and the rest of its walk list, which
// every register and fetch answer carries from then on as `bridge` and
// `bridges`; no arguments put the 0.5.x shape back.
func (mr *MockRelay) SetBridges(pickThenRest ...string) {
	mr.mu.Lock()
	defer mr.mu.Unlock()
	mr.bridges = append([]string(nil), pickThenRest...)
}

// steering adds the pick and the walk list to an answer, when set.
func (mr *MockRelay) steering(answer map[string]any) {
	mr.mu.RLock()
	defer mr.mu.RUnlock()
	if len(mr.bridges) > 0 {
		answer["bridge"] = mr.bridges[0]
		answer["bridges"] = mr.bridges
	}
}

// KnockPolls returns how many GET /knock the relay saw.
func (mr *MockRelay) KnockPolls() int64 { return mr.knockPolls.Load() }

// KnockPosts returns how many POST /knock the relay saw.
func (mr *MockRelay) KnockPosts() int64 { return mr.knockPosts.Load() }

// InvitePolls returns how many GET /invite/answer the relay saw.
func (mr *MockRelay) InvitePolls() int64 { return mr.invitePolls.Load() }

// InviteAnswers returns how many POST /invite/answer the relay accepted.
func (mr *MockRelay) InviteAnswers() int64 { return mr.inviteAnswers.Load() }

// PresenceGets returns how many GET /presence the relay saw.
func (mr *MockRelay) PresenceGets() int64 { return mr.presenceGets.Load() }

// unavailable is the one body 404, 409 and 410 share on the invite routes.
func unavailable(w http.ResponseWriter, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write([]byte(`{"message":"invite unavailable"}`))
}

func readBlobBody(r *http.Request, limit int) (blob string, ttl int, ok bool) {
	body, err := io.ReadAll(io.LimitReader(r.Body, int64(limit)+1024))
	if err != nil {
		return "", 0, false
	}
	defer r.Body.Close()
	var payload struct {
		Blob string `json:"blob"`
		TTL  int    `json:"ttl_s"`
	}
	if err := json.Unmarshal(body, &payload); err != nil || payload.Blob == "" || len(payload.Blob) > limit {
		return "", 0, false
	}
	return payload.Blob, payload.TTL, true
}

// handleInvite: POST stores the inviter's blob under the id (201; 409 when
// the id holds a different blob); GET returns it (200), 404 unknown or
// expired, 409 once answered.
func (mr *MockRelay) handleInvite(w http.ResponseWriter, r *http.Request) {
	id := mr.extractToken(r)
	if len(id) < 40 || len(id) > 50 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	switch r.Method {
	case http.MethodPost:
		blob, ttl, ok := readBlobBody(r, 8<<10)
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if ttl <= 0 {
			ttl = 600
		}
		if ttl > 604800 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mr.mu.Lock()
		defer mr.mu.Unlock()
		if inv, held := mr.invites[id]; held && time.Now().Before(inv.expires) && inv.blob != blob {
			unavailable(w, http.StatusConflict)
			return
		}
		mr.invites[id] = &mockInvite{blob: blob, expires: time.Now().Add(time.Duration(ttl) * time.Second)}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("{}"))
	case http.MethodGet:
		mr.mu.RLock()
		inv, held := mr.invites[id]
		mr.mu.RUnlock()
		if !held || time.Now().After(inv.expires) {
			unavailable(w, http.StatusNotFound)
			return
		}
		if inv.answer != "" || inv.delivered {
			unavailable(w, http.StatusConflict)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"blob": inv.blob})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// handleInviteAnswer: POST stores the one answer (201; 404 unknown; 409 a
// different answer is held or the answer was delivered); GET long-polls for
// it (200 and the answer is gone, 204 after Hold, 404 unknown, 410 delivered).
func (mr *MockRelay) handleInviteAnswer(w http.ResponseWriter, r *http.Request) {
	id := mr.extractToken(r)
	if len(id) < 40 || len(id) > 50 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	switch r.Method {
	case http.MethodPost:
		if mr.RefuseAnswers.Add(-1) >= 0 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		mr.RefuseAnswers.Store(0)
		blob, _, ok := readBlobBody(r, 8<<10)
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mr.mu.Lock()
		defer mr.mu.Unlock()
		inv, held := mr.invites[id]
		if !held || time.Now().After(inv.expires) {
			unavailable(w, http.StatusNotFound)
			return
		}
		if inv.delivered || (inv.answer != "" && inv.answer != blob) {
			unavailable(w, http.StatusConflict)
			return
		}
		inv.answer = blob
		mr.inviteAnswers.Add(1)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("{}"))
	case http.MethodGet:
		mr.invitePolls.Add(1)
		deadline := time.Now().Add(mr.Hold)
		for {
			mr.mu.Lock()
			inv, held := mr.invites[id]
			if !held || time.Now().After(inv.expires) {
				mr.mu.Unlock()
				unavailable(w, http.StatusNotFound)
				return
			}
			if inv.delivered {
				mr.mu.Unlock()
				unavailable(w, http.StatusGone)
				return
			}
			if inv.answer != "" {
				answer := inv.answer
				inv.delivered = true
				mr.mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]string{"blob": answer})
				return
			}
			mr.mu.Unlock()
			if time.Now().After(deadline) || r.Context().Err() != nil {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// handleKnock: POST keeps one knock per token (a newer one replaces it);
// GET with a comma-separated bearer long-polls for any of them and removes
// what it returns.
func (mr *MockRelay) handleKnock(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		token := mr.extractToken(r)
		if len(token) < 40 || len(token) > 50 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		blob, _, ok := readBlobBody(r, 4<<10)
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mr.mu.Lock()
		mr.knocks[token] = blob
		mr.mu.Unlock()
		mr.knockPosts.Add(1)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("{}"))
	case http.MethodGet:
		tokens := strings.Split(mr.extractToken(r), ",")
		if len(tokens) == 0 || len(tokens) > 64 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for _, t := range tokens {
			if len(t) < 40 || len(t) > 50 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}
		mr.knockPolls.Add(1)
		deadline := time.Now().Add(mr.Hold)
		for {
			found := make(map[string]map[string]string)
			mr.mu.Lock()
			for _, t := range tokens {
				if blob, ok := mr.knocks[t]; ok {
					found[t] = map[string]string{"blob": blob}
					delete(mr.knocks, t)
				}
			}
			mr.mu.Unlock()
			if len(found) > 0 {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(found)
				return
			}
			if time.Now().After(deadline) || r.Context().Err() != nil {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// handlePresence: POST records a heartbeat; GET answers 200 or 404 for one
// token, and a JSON map for a comma-separated bearer (the batched form).
func (mr *MockRelay) handlePresence(w http.ResponseWriter, r *http.Request) {
	bearer := mr.extractToken(r)
	switch r.Method {
	case http.MethodPost:
		if len(bearer) < 40 || len(bearer) > 50 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mr.mu.Lock()
		mr.presence[bearer] = time.Now()
		mr.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		mr.presenceGets.Add(1)
		seen := func(t string) bool {
			mr.mu.RLock()
			at, ok := mr.presence[t]
			mr.mu.RUnlock()
			return ok && time.Since(at) < 60*time.Second
		}
		if !strings.Contains(bearer, ",") {
			if seen(bearer) {
				w.WriteHeader(http.StatusOK)
			} else {
				w.WriteHeader(http.StatusNotFound)
			}
			return
		}
		out := make(map[string]bool)
		for _, t := range strings.Split(bearer, ",") {
			if t == "" {
				continue
			}
			if len(t) < 40 || len(t) > 50 || len(out) >= 64 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			out[t] = seen(t)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// Close shuts down the mock relay.
// SetProbeReachable makes /probe answer with a fixed verdict. Unset, the relay
// behaves like one without the endpoint and answers 404.
func (mr *MockRelay) SetProbeReachable(reachable bool) {
	mr.mu.Lock()
	defer mr.mu.Unlock()
	mr.probe = &reachable
}

func (mr *MockRelay) handleProbe(w http.ResponseWriter, r *http.Request) {
	mr.mu.Lock()
	verdict := mr.probe
	mr.mu.Unlock()
	if verdict == nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"reachable":%v}`, *verdict)
}

func (mr *MockRelay) Close() {
	mr.Server.Close()
}

// URL returns the relay base URL.
func (mr *MockRelay) URL() string {
	return mr.Server.URL
}

// EntryCount returns how many registrations are stored.
func (mr *MockRelay) EntryCount() int {
	mr.mu.RLock()
	defer mr.mu.RUnlock()
	return len(mr.store)
}

// Clear removes all stored registrations.
func (mr *MockRelay) Clear() {
	mr.mu.Lock()
	defer mr.mu.Unlock()
	mr.store = make(map[string]string)
}

func (mr *MockRelay) extractToken(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		return ""
	}
	return strings.TrimPrefix(auth, "Bearer ")
}

func (mr *MockRelay) handleRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	token := mr.extractToken(r)
	if token == "" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	defer r.Body.Close()

	var payload struct {
		Blob string `json:"blob"`
	}
	if err := json.Unmarshal(body, &payload); err != nil || payload.Blob == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	mr.mu.Lock()
	mr.store[token] = string(body)
	mr.mu.Unlock()

	answer := map[string]any{}
	mr.steering(answer)
	if len(answer) == 0 {
		w.WriteHeader(http.StatusCreated)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(answer)
}

func (mr *MockRelay) handleFetch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	token := mr.extractToken(r)
	if token == "" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	mr.mu.RLock()
	data, ok := mr.store[token]
	mr.mu.RUnlock()

	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	answer := map[string]any{}
	_ = json.Unmarshal([]byte(data), &answer) // the stored registration: {"blob": ...}
	mr.steering(answer)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(answer)
}
