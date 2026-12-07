// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"
)

// lineTransport carries one JSON-RPC message per line over a byte stream: a
// child process's standard streams, or any pipe.
type lineTransport struct {
	w       io.WriteCloser
	onClose func() error

	wmu sync.Mutex // one writer at a time: a message is one whole line

	pmu     sync.Mutex
	pending map[int64]chan *rpcMessage
	failed  error // set when the read side ended; no request can be answered after it
	done    chan struct{}
}

// newLineTransport starts reading r. onClose, when not nil, runs after w is
// closed (it ends the child process).
func newLineTransport(r io.Reader, w io.WriteCloser, onClose func() error) *lineTransport {
	t := &lineTransport{
		w:       w,
		onClose: onClose,
		pending: map[int64]chan *rpcMessage{},
		done:    make(chan struct{}),
	}
	go t.readLoop(r)
	return t
}

func (t *lineTransport) setEra(bool, string) {}

func (t *lineTransport) readLoop(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), MaxMessage)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var m rpcMessage
		if json.Unmarshal(line, &m) != nil {
			continue // not a message: a server that prints on stdout by mistake
		}
		switch {
		case m.isAnswer():
			t.deliver(&m)
		case m.Method != "" && len(m.ID) > 0:
			t.answerServer(&m)
		}
		// A notification needs no answer.
	}
	err := sc.Err()
	if err == nil {
		err = io.EOF
	}
	t.fail(fmt.Errorf("the server's output ended: %w", err))
}

func (t *lineTransport) deliver(m *rpcMessage) {
	var id int64
	if json.Unmarshal(m.ID, &id) != nil {
		return
	}
	t.pmu.Lock()
	ch := t.pending[id]
	delete(t.pending, id)
	t.pmu.Unlock()
	if ch != nil {
		ch <- m // buffered: the waiter may have left
	}
}

// answerServer answers a request the server sends to the client. An older
// server may ping; this client offers nothing else.
func (t *lineTransport) answerServer(m *rpcMessage) {
	type reply struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  any             `json:"result,omitempty"`
		Error   *RPCError       `json:"error,omitempty"`
	}
	out := reply{JSONRPC: "2.0", ID: m.ID}
	if m.Method == "ping" {
		out.Result = map[string]any{}
	} else {
		out.Error = &RPCError{Code: -32601, Message: "method not found: " + m.Method}
	}
	_ = t.write(out)
}

func (t *lineTransport) fail(err error) {
	t.pmu.Lock()
	if t.failed == nil {
		t.failed = err
		close(t.done)
	}
	t.pmu.Unlock()
}

func (t *lineTransport) write(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	t.wmu.Lock()
	defer t.wmu.Unlock()
	_, err = t.w.Write(append(b, '\n'))
	return err
}

func (t *lineTransport) forget(id int64) {
	t.pmu.Lock()
	delete(t.pending, id)
	t.pmu.Unlock()
}

func (t *lineTransport) roundTrip(ctx context.Context, req *rpcRequest, _ string) (*rpcMessage, error) {
	if req.ID == nil {
		return nil, t.write(req)
	}
	id := *req.ID
	ch := make(chan *rpcMessage, 1)
	t.pmu.Lock()
	if t.failed != nil {
		t.pmu.Unlock()
		return nil, t.failed
	}
	t.pending[id] = ch
	t.pmu.Unlock()

	if err := t.write(req); err != nil {
		t.forget(id)
		return nil, err
	}
	select {
	case m := <-ch:
		return m, nil
	case <-ctx.Done():
		t.forget(id)
		// The first request to a server of unknown age gets no cancel: an
		// older server expects nothing but initialize before the handshake.
		if req.Method != "server/discover" {
			_ = t.write(&rpcRequest{JSONRPC: "2.0", Method: "notifications/cancelled",
				Params: map[string]any{"requestId": id, "reason": "the caller stopped waiting"}})
		}
		return nil, ctx.Err()
	case <-t.done:
		t.pmu.Lock()
		err := t.failed
		t.pmu.Unlock()
		return nil, err
	}
}

func (t *lineTransport) close() error {
	err := t.w.Close()
	if t.onClose != nil {
		if cerr := t.onClose(); err == nil {
			err = cerr
		}
	}
	return err
}

// startStdio runs the server program and speaks to it over its standard
// streams. The program gets this process's environment, as an authenticated
// bridge reads its token from there.
func startStdio(spec Spec, opt Options) (*lineTransport, error) {
	if len(spec.Command) == 0 {
		return nil, errors.New("no server program to run")
	}
	cmd := exec.Command(spec.Command[0], spec.Command[1:]...) // #nosec G204 -- the person named this program
	cmd.Env = os.Environ()
	cmd.Stderr = opt.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	// The child writes into a pipe of ours, so Wait can end while the last
	// lines are still being read.
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", spec.Command[0], err)
	}
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		_ = pw.Close()
		close(exited)
	}()
	grace := opt.exitGrace()
	onClose := func() error {
		// Closing stdin asks the server to leave. One that does not is ended.
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-exited:
		case <-timer.C:
			_ = cmd.Process.Kill()
			<-exited
		}
		return nil
	}
	return newLineTransport(pr, stdin, onClose), nil
}
