// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package call

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/kdlink/mailbox"
	"github.com/KeibiSoft/KeibiDrop/internal/mcpfs/catalog"
	"github.com/KeibiSoft/KeibiDrop/internal/mcpfs/client"
	"github.com/KeibiSoft/KeibiDrop/internal/mcpfs/export"
)

// Backend runs the calls. *client.Client is one.
type Backend interface {
	CallTool(ctx context.Context, name string, args json.RawMessage) (*client.ToolResult, error)
	ReadResource(ctx context.Context, uri string) ([]client.Content, error)
}

// Owner answers the calls of one exported folder.
type Owner struct {
	// Root is the exported folder.
	Root string
	// State is a folder only this machine sees. It holds one marker per
	// request this owner took, and the call log. It must not be inside a
	// shared folder: a marker that another machine could delete would let a
	// request run twice.
	State string
	// Catalog is what the folder lists.
	Catalog *catalog.Server
	// Backend is the server.
	Backend Backend
	// Allow reports whether the named tool may be called through the folder.
	// Nil allows none.
	Allow func(tool string) bool
	// AllowRead reports whether the resource at the address may be read
	// through the folder. Nil allows none.
	AllowRead func(uri string) bool
	// Limit bounds one call. Zero means 2 minutes. The server is a program of
	// someone else: without a bound, one that never answers would hold the
	// caller for good.
	Limit time.Duration
	// Log receives one line per call. Nil writes none.
	Log io.Writer
	// Pace sets the waits between looks.
	Pace Pace
	// Parallel is how many calls may run at one time. Zero or one runs each
	// call before the next is looked at.
	Parallel int

	mu       sync.Mutex
	inflight map[string]bool
	// claimed holds the requests whose marker this owner made, until a sweep
	// drops the marker. A marker that is there and is not in it was left by an
	// owner that stopped.
	claimed map[string]bool
	running sync.WaitGroup
}

const claims = "claims"

func (o *Owner) limit() time.Duration {
	if o.Limit > 0 {
		return o.Limit
	}
	return 2 * time.Minute
}

func (o *Owner) logf(format string, a ...any) {
	if o.Log != nil {
		fmt.Fprintf(o.Log, "%s %s\n", time.Now().UTC().Format(time.RFC3339), fmt.Sprintf(format, a...))
	}
}

// Serve answers calls until ctx ends.
func (o *Owner) Serve(ctx context.Context) error {
	pace := o.Pace.withDefaults()
	if err := os.MkdirAll(filepath.Join(o.State, claims), 0o700); err != nil {
		return err
	}
	o.sweep()
	quiet := 0
	for {
		n, err := o.Once(ctx)
		if err != nil {
			return err
		}
		if n > 0 {
			quiet = 0
		} else if quiet < pace.QuietPasses {
			quiet++
			if quiet == pace.QuietPasses {
				o.sweep() // going idle: drop what no caller waits for any more
			}
		}
		wait := pace.Busy
		if quiet >= pace.QuietPasses {
			wait = pace.Idle
		}
		if err := pace.Wait(ctx, wait); err != nil {
			o.running.Wait()
			return nil // ctx ended: the normal way out
		}
	}
}

// begin takes one of the Parallel places for id. It reports false when id is
// already running or every place is taken.
func (o *Owner) begin(id string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.inflight == nil {
		o.inflight = map[string]bool{}
	}
	if o.inflight[id] || len(o.inflight) >= max(o.Parallel, 1) {
		return false
	}
	o.inflight[id] = true
	return true
}

// noteClaim records that this owner made the marker of id.
func (o *Owner) noteClaim(id string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.claimed == nil {
		o.claimed = map[string]bool{}
	}
	o.claimed[id] = true
}

// claimedHere reports whether this owner made the marker of id.
func (o *Owner) claimedHere(id string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.claimed[id]
}

func (o *Owner) end(id string) {
	o.mu.Lock()
	delete(o.inflight, id)
	o.mu.Unlock()
}

// pending lists the request IDs in calls/, oldest first: an ID starts with
// its time.
func (o *Owner) pending() []string {
	ents, err := os.ReadDir(filepath.Join(o.Root, export.Calls))
	if err != nil {
		return nil
	}
	var ids []string
	for _, e := range ents {
		id, isJSON := strings.CutSuffix(e.Name(), ".json")
		// A regular file only: not a folder, and not a link or a pipe that
		// someone put there to be read.
		if isJSON && e.Type().IsRegular() && mailbox.ValidName(id) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// The call log is the owner's record of who asked for what. The caller writes
// the sender, the tool and the address, so each is quoted: one call is one
// line, whatever those hold.

// Once answers every request that waits now and returns how many it took.
func (o *Owner) Once(ctx context.Context) (int, error) {
	if err := os.MkdirAll(filepath.Join(o.State, claims), 0o700); err != nil {
		return 0, err
	}
	taken := 0
	for _, id := range o.pending() {
		if ctx.Err() != nil {
			return taken, nil
		}
		resultFile := filepath.Join(o.Root, export.Results, id+".json")
		if _, err := os.Stat(resultFile); err == nil {
			continue // answered; the caller has not taken it yet
		}
		if !o.begin(id) {
			continue // it runs now, or every place is taken: the next look takes it
		}
		// The marker comes before the call. A request whose marker is there
		// already, with no answer, was in an owner's hands when it stopped.
		claim, err := os.OpenFile(filepath.Join(o.State, claims, id), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			o.end(id)
			if !errors.Is(err, os.ErrExist) {
				return taken, fmt.Errorf("the state folder %s cannot be written: %w", o.State, err)
			}
			if o.claimedHere(id) {
				// This owner answered it and the caller took the answer. The
				// request is still listed for a moment: through Teleport the
				// caller's remove lands about a second later. It is done.
				continue
			}
			taken++
			o.answer(Result{ID: id, Status: StatusMaybeRan,
				Message: "the sharing machine stopped during this call; it may have run. It is not run again."})
			continue
		}
		_ = claim.Close()
		o.noteClaim(id)
		taken++
		if o.Parallel <= 1 {
			o.answer(o.run(ctx, id))
			o.end(id)
			continue
		}
		o.running.Add(1)
		go func() {
			defer o.running.Done()
			defer o.end(id)
			o.answer(o.run(ctx, id))
		}()
	}
	return taken, nil
}

// answer writes one answer file.
func (o *Owner) answer(res Result) {
	data, err := json.Marshal(res)
	if err != nil {
		data, _ = json.Marshal(Result{ID: res.ID, Status: StatusFailed, Message: "the answer cannot be written as JSON"})
	}
	dir := filepath.Join(o.Root, export.Results)
	if err := os.MkdirAll(dir, 0o700); err == nil {
		err = mailbox.WriteAtomic(filepath.Join(dir, res.ID+".json"), data, 0o600)
		if err != nil {
			o.logf("%s answer not written: %v", res.ID, err)
		}
	}
}

// run reads one request, checks it and calls the server.
func (o *Owner) run(ctx context.Context, id string) Result {
	start := time.Now()
	res := Result{ID: id}
	done := func(status, msg string) Result {
		res.Status, res.Message = status, msg
		res.TookMS = time.Since(start).Milliseconds()
		return res
	}
	raw, err := export.ReadCapped(filepath.Join(o.Root, export.Calls, id+".json"), MaxArguments)
	switch {
	case errors.Is(err, export.ErrTooLarge):
		o.logf("%s refused: over the limit", id)
		return done(StatusRefused, fmt.Sprintf("the request is over the limit of %d bytes", MaxArguments))
	case errors.Is(err, os.ErrNotExist):
		return done(StatusRefused, "the request file is gone")
	case err != nil:
		return done(StatusRefused, "the request file cannot be read")
	}
	var req Request
	if err := json.Unmarshal(raw, &req); err != nil || req.ID != id {
		o.logf("%s refused: not a request with this ID", id)
		return done(StatusRefused, "the request file is not a request with this ID")
	}

	cctx, cancel := context.WithTimeout(ctx, o.limit())
	defer cancel()
	switch {
	case req.Read != "" && req.Tool == "":
		if o.AllowRead == nil || !o.AllowRead(req.Read) {
			o.logf("%s from=%q read=%q refused", id, req.From, req.Read)
			return done(StatusRefused, "the owner does not share a read of "+req.Read)
		}
		parts, err := o.Backend.ReadResource(cctx, req.Read)
		if err != nil {
			o.logf("%s from=%q read=%q failed: %q", id, req.From, req.Read, err.Error())
			return done(StatusFailed, err.Error())
		}
		for _, p := range parts {
			res.Parts = append(res.Parts, Part{URI: p.URI, MimeType: p.MimeType, Text: p.Text, Blob: p.Blob, IsBlob: p.IsBlob})
		}
		o.logf("%s from=%q read=%q ok", id, req.From, req.Read)
		return done(StatusOK, "")
	case req.Tool != "" && req.Read == "":
		tool, found := o.Catalog.FindTool(req.Tool)
		if !found || tool.Name != req.Tool {
			o.logf("%s from=%q tool=%q refused: no such tool", id, req.From, req.Tool)
			return done(StatusRefused, "this server has no tool named "+req.Tool)
		}
		if o.Allow == nil || !o.Allow(tool.Name) {
			o.logf("%s from=%q tool=%q refused: not shared", id, req.From, req.Tool)
			return done(StatusRefused, "the owner does not share the tool "+req.Tool)
		}
		args := req.Arguments
		if len(args) == 0 {
			args = json.RawMessage("{}")
		}
		if err := Check(tool.InputSchema, args); err != nil {
			o.logf("%s from=%q tool=%q refused: %q", id, req.From, req.Tool, err.Error())
			return done(StatusRefused, err.Error())
		}
		out, err := o.Backend.CallTool(cctx, tool.Name, args)
		if err != nil {
			o.logf("%s from=%q tool=%q failed: %q", id, req.From, req.Tool, err.Error())
			return done(StatusFailed, err.Error())
		}
		res.Tool = out
		o.logf("%s from=%q tool=%q ok", id, req.From, req.Tool)
		return done(StatusOK, "")
	}
	return done(StatusRefused, "a request names one tool, or one resource to read")
}

// sweep removes what no caller waits for any more: an answer whose request
// is gone (the caller took the request back), and a marker whose request and
// answer are both gone.
func (o *Owner) sweep() {
	exists := func(dir, id string) bool {
		_, err := os.Stat(filepath.Join(o.Root, dir, id+".json"))
		return err == nil
	}
	if ents, err := os.ReadDir(filepath.Join(o.Root, export.Results)); err == nil {
		for _, e := range ents {
			id, isJSON := strings.CutSuffix(e.Name(), ".json")
			if isJSON && mailbox.ValidName(id) && !exists(export.Calls, id) {
				_ = os.Remove(filepath.Join(o.Root, export.Results, e.Name()))
			}
		}
	}
	if ents, err := os.ReadDir(filepath.Join(o.State, claims)); err == nil {
		for _, e := range ents {
			if id := e.Name(); !exists(export.Calls, id) && !exists(export.Results, id) {
				_ = os.Remove(filepath.Join(o.State, claims, id))
				o.mu.Lock()
				delete(o.claimed, id)
				o.mu.Unlock()
			}
		}
	}
}
