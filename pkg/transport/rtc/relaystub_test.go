// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: An in-process stand-in for the relay's /rtc route:
// ABOUTME: one queue per bearer token, seqs that rise with the clock, a long-poll by cursor.

package rtc

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"time"
)

type stubMessage struct {
	Seq  uint64 `json:"seq"`
	Role string `json:"role"`
	Blob string `json:"blob"`
}

// relayStub answers POST /rtc and GET /rtc?after= as the relay does, with a
// shorter hold so a test never waits 25 s on an empty queue.
type relayStub struct {
	mu     sync.Mutex
	cond   *sync.Cond
	queues map[string][]stubMessage
	hold   time.Duration
	last   uint64
	Posts  int
	// Route false makes every request a 404: a relay without /rtc.
	Route bool
	srv   *httptest.Server
}

func newRelayStub(hold time.Duration) *relayStub {
	s := &relayStub{queues: map[string][]stubMessage{}, hold: hold, Route: true}
	s.cond = sync.NewCond(&s.mu)
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	return s
}

func (s *relayStub) URL() string { return s.srv.URL }
func (s *relayStub) Close()      { s.srv.Close() }

func (s *relayStub) serve(w http.ResponseWriter, r *http.Request) {
	if !s.Route || r.URL.Path != "/rtc" {
		http.NotFound(w, r)
		return
	}
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if len(token) < 40 || len(token) > 50 {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch r.Method {
	case http.MethodPost:
		var msg stubMessage
		if err := json.NewDecoder(r.Body).Decode(&msg); err != nil || msg.Blob == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch msg.Role {
		case RoleOffer, RoleAnswer, RoleICE:
		default:
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		if len(s.queues[token]) >= 64 {
			s.mu.Unlock()
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		seq := uint64(time.Now().UnixMicro())
		if seq <= s.last {
			seq = s.last + 1
		}
		s.last = seq
		msg.Seq = seq
		s.queues[token] = append(s.queues[token], msg)
		s.Posts++
		s.cond.Broadcast()
		s.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]uint64{"seq": seq})
	case http.MethodGet:
		after, _ := strconv.ParseUint(r.URL.Query().Get("after"), 10, 64)
		deadline := time.Now().Add(s.hold)
		ctx := r.Context()
		stop := make(chan struct{})
		go func() {
			select {
			case <-ctx.Done():
			case <-stop:
			}
			s.mu.Lock()
			s.cond.Broadcast()
			s.mu.Unlock()
		}()
		defer close(stop)
		s.mu.Lock()
		for {
			var out []stubMessage
			for _, m := range s.queues[token] {
				if m.Seq > after {
					out = append(out, m)
				}
			}
			if len(out) > 0 {
				s.mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string][]stubMessage{"messages": out})
				return
			}
			if ctx.Err() != nil || !time.Now().Before(deadline) {
				s.mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
				return
			}
			// Wake on a post, on the client leaving, or on the hold's end.
			t := time.AfterFunc(time.Until(deadline), func() {
				s.mu.Lock()
				s.cond.Broadcast()
				s.mu.Unlock()
			})
			s.cond.Wait()
			t.Stop()
		}
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}
