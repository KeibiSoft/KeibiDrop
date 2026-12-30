// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// Package call carries a tool call as two small files in an exported folder:
// the caller writes a request into calls/, the machine that shares the folder
// runs the tool and writes the answer into results/. Any file system that
// both machines see is enough, so a call crosses a Teleport folder with no
// network code of its own.
package call

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/kdlink/mailbox"
	"github.com/KeibiSoft/KeibiDrop/internal/mcpfs/client"
	"github.com/KeibiSoft/KeibiDrop/internal/mcpfs/export"
)

// MaxArguments is the largest request file the owner reads: the 8 MiB of
// arguments OpenAI's mcpfs allows, and room for the fields around them.
const MaxArguments = 8<<20 + 64<<10

// MaxAnswer is the largest answer file the caller reads. A server message is
// at most client.MaxMessage; an answer holds one, with resource bytes written
// a second time as JSON text.
const MaxAnswer = 64 << 20

// Request is one call, as the caller writes it. It names a tool to run, or a
// resource to read.
type Request struct {
	ID        string          `json:"id"`
	Tool      string          `json:"tool,omitempty"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	Read      string          `json:"read,omitempty"`
	From      string          `json:"from,omitempty"`
	Created   string          `json:"created,omitempty"`
}

// What became of a call.
const (
	// StatusOK: the server answered. For a tool, the answer may itself say
	// that the tool failed (Tool.IsError).
	StatusOK = "ok"
	// StatusRefused: the owner did not run it. The tool is not shared, does
	// not exist, or the arguments do not fit its schema.
	StatusRefused = "refused"
	// StatusFailed: the owner tried, and the server did not answer or
	// answered a protocol error.
	StatusFailed = "failed"
	// StatusMaybeRan: the owner stopped while this call was in its hands. The
	// tool may have run. The owner never runs one request twice.
	StatusMaybeRan = "maybe_ran"
)

// Part is one part of a read resource in an answer file.
type Part struct {
	URI      string `json:"uri,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
	Text     string `json:"text,omitempty"`
	Blob     []byte `json:"blob,omitempty"`
	IsBlob   bool   `json:"isBlob,omitempty"`
}

// Result is the answer file.
type Result struct {
	ID      string             `json:"id"`
	Status  string             `json:"status"`
	Message string             `json:"message,omitempty"`
	Tool    *client.ToolResult `json:"result,omitempty"`
	Parts   []Part             `json:"contents,omitempty"`
	TookMS  int64              `json:"took_ms"`
}

// Waiter waits between two looks at a folder. The default sleeps; a test
// gives one that does not.
type Waiter func(ctx context.Context, d time.Duration) error

// Sleep is the Waiter of production.
func Sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Pace is how often each side looks at the folder. A folder has no way to
// wake a reader, so each side looks again after a short wait.
type Pace struct {
	// Caller is the wait between two looks for the answer. Zero means 25 ms.
	Caller time.Duration
	// Busy and Idle are the owner's waits: Busy while calls keep coming,
	// Idle after QuietPasses looks that found none. Zero means 50 ms and 250 ms:
	// the first call after a pause waits a quarter of a second at most.
	Busy, Idle time.Duration
	// QuietPasses is how many empty looks make the owner idle. Zero means 200.
	QuietPasses int
	// Wait replaces Sleep.
	Wait Waiter
}

func (p Pace) withDefaults() Pace {
	if p.Caller <= 0 {
		p.Caller = 25 * time.Millisecond
	}
	if p.Busy <= 0 {
		p.Busy = 50 * time.Millisecond
	}
	if p.Idle <= 0 {
		p.Idle = 250 * time.Millisecond
	}
	if p.QuietPasses <= 0 {
		p.QuietPasses = 200
	}
	if p.Wait == nil {
		p.Wait = Sleep
	}
	return p
}

// safeName turns s into a name the request file name can carry.
func safeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	if b.Len() == 0 {
		return "caller"
	}
	if b.Len() > 40 {
		return b.String()[:40]
	}
	return b.String()
}

// ErrNoAnswer is returned by Send when the owner wrote no answer in time.
var ErrNoAnswer = errors.New("no answer: is the machine that shares this folder running kd mcpfs?")

// Send writes req into the folder at root and waits for its answer. It gives
// the request its ID. When ctx ends first it takes the request back, so an
// owner that looks later does not run a call nobody waits for.
func Send(ctx context.Context, root string, req Request, pace Pace) (*Result, error) {
	pace = pace.withDefaults()
	now := time.Now()
	req.From = safeName(req.From)
	req.ID = mailbox.NewID(now, req.From)
	req.Created = now.UTC().Format(time.RFC3339)
	data, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if len(data) > MaxArguments {
		return nil, fmt.Errorf("the arguments take %d bytes, the limit is %d", len(data), MaxArguments)
	}
	callFile := filepath.Join(root, export.Calls, req.ID+".json")
	resultFile := filepath.Join(root, export.Results, req.ID+".json")
	if err := os.MkdirAll(filepath.Dir(callFile), 0o700); err != nil {
		return nil, err
	}
	if err := mailbox.WriteAtomic(callFile, data, 0o600); err != nil {
		return nil, fmt.Errorf("write the request: %w", err)
	}
	for {
		raw, err := export.ReadCapped(resultFile, MaxAnswer)
		if errors.Is(err, export.ErrTooLarge) {
			// The owner's machine is not this one: an answer of any size is not read.
			_ = os.Remove(callFile)
			return nil, fmt.Errorf("the answer is over %d MiB and was not read", MaxAnswer>>20)
		}
		if err == nil {
			var res Result
			if json.Unmarshal(raw, &res) == nil && res.ID == req.ID {
				// The answer first, then the request: an answer with no
				// request beside it is one its caller has taken.
				_ = os.Remove(resultFile)
				_ = os.Remove(callFile)
				return &res, nil
			}
		}
		if err := pace.Wait(ctx, pace.Caller); err != nil {
			_ = os.Remove(callFile)
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, ErrNoAnswer
			}
			return nil, err
		}
	}
}
