// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// Package mailbox is the on-disk format: folders, message files and their
// names.
package mailbox

import (
	"bufio"
	"crypto/rand"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/kdlink/proto"
)

// Box is one peer's mailbox: Shared/<name>.
type Box struct{ Root string }

// Folder names inside a Box.
const (
	Inbox = "inbox" // new messages for this peer; the friends write them here
	Read  = "read"  // messages already read; the sender sees them here
	Sent  = "sent"  // copies of what this peer sent
)

// Dir is the path of folder f.
func (b Box) Dir(f string) string { return filepath.Join(b.Root, f) }

// Path is the path of name inside folder f.
func (b Box) Path(f, name string) string { return filepath.Join(b.Root, f, name) }

// PeerFolders are the folders of a peer's mailbox in the shared folder.
var PeerFolders = []string{Inbox, Read, Sent}

// SetupPeer creates a peer's folders. It is safe to run twice.
func (b Box) SetupPeer() error {
	for _, f := range PeerFolders {
		if err := os.MkdirAll(b.Dir(f), 0o700); err != nil {
			return err
		}
	}
	return nil
}

// ValidName reports whether s is a safe message or peer name: letters,
// digits, dot, dash and underscore, not empty, not starting with a dot. That
// rules out every path separator and "..", on every OS.
func ValidName(s string) bool {
	if s == "" || s[0] == '.' || len(s) > 200 {
		return false
	}
	for _, r := range s {
		ok := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			r == '.' || r == '-' || r == '_'
		if !ok {
			return false
		}
	}
	return true
}

// CheckName returns an invalid_argument error unless ValidName(s).
func CheckName(kind, s string) error {
	if !ValidName(s) {
		return proto.Errorf(proto.Invalid, "bad %s name %q: use letters, digits, '.', '-' and '_'", kind, s)
	}
	return nil
}

// HostName is this machine's short name: the host name up to its first dot,
// with anything outside the name alphabet turned into '-'.
func HostName() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		h = "host"
	}
	if i := strings.IndexByte(h, '.'); i > 0 {
		h = h[:i]
	}
	var b strings.Builder
	for _, r := range h {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

// NewID is a message id: UTC time, the sender's name, five random digits.
func NewID(now time.Time, from string) string {
	n, err := rand.Int(rand.Reader, big.NewInt(100000))
	if err != nil {
		n = big.NewInt(now.UnixNano() % 100000)
	}
	return fmt.Sprintf("%s-%s-%05d", now.UTC().Format("20060102T150405Z"), from, n.Int64())
}

// Compose returns a message's full text: the header lines, a blank line, the
// body.
func Compose(from, id, subject, body string, now time.Time) string {
	subject = strings.ReplaceAll(strings.ReplaceAll(subject, "\r", " "), "\n", " ")
	return fmt.Sprintf("From: %s\nDate: %s\nId: %s\nSubject: %s\n\n%s",
		from, now.UTC().Format("2006-01-02T15:04:05Z"), id, subject, body)
}

// Header is a message's header lines.
type Header struct{ From, Date, ID, Subject string }

// ParseHeader reads the header lines of a message's text.
func ParseHeader(text string) Header {
	var h Header
	sc := bufio.NewScanner(strings.NewReader(text))
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			break
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		switch k {
		case "From":
			h.From = v
		case "Date":
			h.Date = v
		case "Id":
			h.ID = v
		case "Subject":
			h.Subject = v
		}
	}
	return h
}

// WriteAtomic writes data to path through a temporary file in the same folder
// and a rename, so a reader never sees half a file.
func WriteAtomic(path string, data []byte, mode os.FileMode) error {
	dir, base := filepath.Split(path)
	f, err := os.CreateTemp(dir, "."+base+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Chmod(tmp, mode)
	}
	if werr == nil {
		werr = os.Rename(tmp, path)
	}
	if werr != nil {
		_ = os.Remove(tmp)
	}
	return werr
}

// Messages lists the message files (*.md, valid names) in folder f, oldest name
// first. Message names start with their UTC time, so the name order is the time
// order.
func (b Box) Messages(f string) ([]string, error) {
	ents, err := os.ReadDir(b.Dir(f))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range ents {
		n := e.Name()
		if !e.IsDir() && strings.HasSuffix(n, ".md") && ValidName(n) {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out, nil
}

// Newest is the newest message name in folder f by modification time, or "".
func (b Box) Newest(f string) string {
	names, _ := b.Messages(f)
	var best string
	var bestT time.Time
	for _, n := range names {
		st, err := os.Stat(b.Path(f, n))
		if err == nil && (best == "" || st.ModTime().After(bestT)) {
			best, bestT = n, st.ModTime()
		}
	}
	return best
}

// Recent lists up to n message names in folder f, newest first by modification
// time.
func (b Box) Recent(f string, n int) []string {
	names, _ := b.Messages(f)
	type entry struct {
		name string
		t    time.Time
	}
	var es []entry
	for _, name := range names {
		if st, err := os.Stat(b.Path(f, name)); err == nil {
			es = append(es, entry{name, st.ModTime()})
		}
	}
	sort.Slice(es, func(i, j int) bool { return es[i].t.After(es[j].t) })
	var out []string
	for i := 0; i < len(es) && i < n; i++ {
		out = append(out, es[i].name)
	}
	return out
}
