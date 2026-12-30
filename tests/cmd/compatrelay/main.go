// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// compatrelay is the relay and bridge the compatibility matrix
// (scripts/compat/run.sh) pairs kd binaries against, standard library only:
// the production ones are private. It prints its two addresses and runs:
//
//	RELAY_URL=http://127.0.0.1:NNNN
//	BRIDGE_ADDR=127.0.0.1:NNNN
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
)

func main() {
	httpAddr := flag.String("http", "127.0.0.1:0", "relay listen address")
	bridgeAddr := flag.String("bridge", "127.0.0.1:0", "bridge listen address")
	expiry := flag.Duration("expiry", 20*time.Second, "how long an unmatched bridge room waits for its partner")
	hint := flag.String("hint", "bridge", "the bridge every register and fetch answer names as `bridge` and as a one-entry `bridges` list (0.6.0): 'bridge' for the bridge this process serves, a host:port, or empty for the pre-0.6.0 shape with neither field")
	flag.Parse()
	log.SetFlags(log.Ltime | log.Lmicroseconds)

	relay := newRelay()
	httpLn, err := net.Listen("tcp", *httpAddr)
	if err != nil {
		log.Fatalf("relay listen: %v", err)
	}
	bridge, err := newBridge(*bridgeAddr, *expiry)
	if err != nil {
		log.Fatalf("bridge listen: %v", err)
	}
	relay.hint = *hint
	if relay.hint == "bridge" {
		relay.hint = bridge.ln.Addr().String()
	}

	fmt.Printf("RELAY_URL=http://%s\n", httpLn.Addr())
	fmt.Printf("BRIDGE_ADDR=%s\n", bridge.ln.Addr())
	_ = os.Stdout.Sync()

	srv := &http.Server{Handler: relay.mux(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.Serve(httpLn); err != nil && err != http.ErrServerClosed {
			log.Printf("relay serve: %v", err)
		}
	}()
	go bridge.serve()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop
	_ = srv.Close()
	bridge.close()
}

// relay keeps one encrypted blob per lookup token, exactly as the engine
// stores and reads it: the blob is opaque here, only the Bearer token routes.
type relay struct {
	mu    sync.RWMutex
	store map[string]string
	// hint is the bridge named in every register and fetch answer, as `bridge`
	// and a one-entry `bridges` list; empty leaves both out, as a 0.5.x relay
	// does. The engine keeps its own bridge: the hint is off its allowlist.
	hint string
}

// steering adds the pick and the one-entry walk list to an answer, when set.
func (r *relay) steering(answer map[string]any) {
	if r.hint != "" {
		answer["bridge"] = r.hint
		answer["bridges"] = []string{r.hint}
	}
}

func newRelay() *relay { return &relay{store: make(map[string]string)} }

func (r *relay) count() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.store)
}

func (r *relay) mux() *http.ServeMux {
	m := http.NewServeMux()
	m.HandleFunc("/register", r.handleRegister)
	m.HandleFunc("/fetch", r.handleFetch)
	// No verdict, like a relay without the endpoint: the engine then dials
	// what the registration says and falls back to the bridge on its own.
	m.HandleFunc("/probe", http.NotFound)
	return m
}

func token(req *http.Request) string {
	auth := req.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		return ""
	}
	return strings.TrimPrefix(auth, "Bearer ")
}

func (r *relay) handleRegister(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	tok := token(req)
	if tok == "" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	body, err := io.ReadAll(io.LimitReader(req.Body, 1<<20))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var payload struct {
		Blob string `json:"blob"`
	}
	if err := json.Unmarshal(body, &payload); err != nil || payload.Blob == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	r.mu.Lock()
	r.store[tok] = string(body)
	r.mu.Unlock()
	log.Printf("[relay] register bytes=%d entries=%d", len(body), r.count())
	answer := map[string]any{}
	r.steering(answer)
	if len(answer) == 0 {
		w.WriteHeader(http.StatusCreated)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(answer)
}

func (r *relay) handleFetch(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	tok := token(req)
	if tok == "" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	r.mu.RLock()
	data, ok := r.store[tok]
	r.mu.RUnlock()
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	answer := map[string]any{}
	_ = json.Unmarshal([]byte(data), &answer) // the stored registration: {"blob": ...}
	r.steering(answer)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(answer)
}

// bridge pairs two connections that present the same 32-byte room token and
// relays bytes between them. A room with no partner closes after expiry, as in
// production, so a later round never pairs with an abandoned socket.
type bridge struct {
	ln      net.Listener
	expiry  time.Duration
	mu      sync.Mutex
	pending map[[32]byte]*waiting
	done    chan struct{}
	once    sync.Once
}

type waiting struct {
	conn net.Conn
	at   time.Time
}

func newBridge(addr string, expiry time.Duration) (*bridge, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	return &bridge{ln: ln, expiry: expiry, pending: make(map[[32]byte]*waiting), done: make(chan struct{})}, nil
}

func (b *bridge) serve() {
	go b.sweep()
	for {
		conn, err := b.ln.Accept()
		if err != nil {
			return
		}
		go b.handle(conn)
	}
}

func (b *bridge) close() {
	b.once.Do(func() {
		close(b.done)
		_ = b.ln.Close()
		b.mu.Lock()
		for tok, w := range b.pending {
			_ = w.conn.Close()
			delete(b.pending, tok)
		}
		b.mu.Unlock()
	})
}

func (b *bridge) handle(conn net.Conn) {
	var tok [32]byte
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.ReadFull(conn, tok[:]); err != nil {
		_ = conn.Close()
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	key := keyID(string(tok[:]))

	b.mu.Lock()
	if peer, ok := b.pending[tok]; ok {
		delete(b.pending, tok)
		b.mu.Unlock()
		log.Printf("[bridge] matched token=%s", key)
		go relayPair(conn, peer.conn)
		return
	}
	b.pending[tok] = &waiting{conn: conn, at: time.Now()}
	b.mu.Unlock()
	log.Printf("[bridge] waiting token=%s", key)
}

func (b *bridge) sweep() {
	t := time.NewTicker(b.expiry / 4)
	defer t.Stop()
	for {
		select {
		case <-b.done:
			return
		case <-t.C:
		}
		b.mu.Lock()
		for tok, w := range b.pending {
			if time.Since(w.at) > b.expiry {
				_ = w.conn.Close()
				delete(b.pending, tok)
				log.Printf("[bridge] expired token=%s", keyID(string(tok[:])))
			}
		}
		b.mu.Unlock()
	}
}

func relayPair(a, c net.Conn) {
	var wg sync.WaitGroup
	cp := func(dst, src net.Conn) {
		defer wg.Done()
		_, _ = io.Copy(dst, src)
		_ = dst.Close()
	}
	wg.Add(2)
	go cp(a, c)
	go cp(c, a)
	wg.Wait()
}

// keyID names a token in the log without echoing request bytes: the first
// eight hex digits of its SHA-256.
func keyID(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:4])
}
