// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
//
// ABOUTME: Send: share a set of files with a contact as one offer,
// ABOUTME: and pull an offer that arrived into the inbox, resumable.

package common

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"github.com/KeibiSoft/KeibiDrop/internal/seam"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/pkg/crypto"
	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
)

func init() {
	session.AdvertiseCap(session.CapSend1)
}

// ErrNoOffer is returned by AcceptOffer and DeclineOffer with nothing offered.
var ErrNoOffer = errors.New("no transfer offer is waiting")

// ErrOfferGone is returned by AcceptOfferID and DeclineOfferID for an id that
// is not the offer waiting: answered, replaced, or from before a restart.
var ErrOfferGone = errors.New("that offer is no longer waiting")

// ErrConnectedElsewhere is returned by Send while a session with another
// friend runs.
//
//nolint:staticcheck // ST1005: user-facing sentence, shown as is.
var ErrConnectedElsewhere = errors.New("You are connected to another friend. Disconnect first.")

// SendAnswerWait is how long a send to a friend with no session waits for the
// friend to accept; the knock lives 60 s on the relay. A variable so a test can
// shrink it.
var SendAnswerWait = 60 * time.Second

// ErrNoAnswer ends a send whose friend did not take the connect in time.
var ErrNoAnswer = errors.New("the friend did not answer")

// noAnswerError names the friend for the person: "Bob did not answer."
type noAnswerError struct{ name string }

func (e noAnswerError) Error() string { return e.name + " did not answer." }
func (e noAnswerError) Unwrap() error { return ErrNoAnswer }

// answerDeadline is the time a send gives the friend fp to arrive.
type answerDeadline struct {
	peer string
	by   time.Time
}

// sendRetryPause spaces the tries of a send that found nobody yet.
var sendRetryPause = 2 * time.Second

// connectAnswering is connectToContactNoKnock for a send: the friend has wait
// to arrive, else ErrNoAnswer. The check runs only between the waits, so a
// friend that arrived in time is never cut off.
func (kd *KeibiDrop) connectAnswering(fp string, wait time.Duration) error {
	d := &answerDeadline{peer: fp, by: time.Now().Add(wait)}
	kd.mu.Lock()
	kd.answerBy = d
	ctx := kd.ctx
	kd.mu.Unlock()
	defer func() {
		kd.mu.Lock()
		if kd.answerBy == d {
			kd.answerBy = nil
		}
		kd.mu.Unlock()
	}()
	for {
		err := kd.connectToContactNoKnock(fp)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, ErrNoAnswer), errors.Is(err, ErrPeerNotOnRelay):
			// The joiner's own minute of polling may end first: the same
			// answer.
			return fmt.Errorf("%w: %w", ErrNoAnswer, err)
		case !noShow(err):
			return err
		case !time.Now().Before(d.by):
			return fmt.Errorf("%w: %w", ErrNoAnswer, err)
		}
		// Nobody was there yet: a room the friend left on the relay at an
		// earlier try, or a dial that found no one. Try again until the time
		// is up, so a friend who accepts meanwhile still connects.
		kd.logger.Info("The friend was not there yet; trying again", "method", "send", "error", err)
		select {
		case <-time.After(sendRetryPause):
		case <-ctx.Done():
			return ctx.Err()
		}
		if kd.connectCancelled.Load() {
			return fmt.Errorf("send: %w", ErrConnectCancelled)
		}
	}
}

// noShow reports whether a connect failed for want of the friend, and not
// for a cancel, a busy slot, a code that does not match, a friend's build
// that is too old, or a relay that refuses.
func noShow(err error) bool {
	for _, e := range []error{ErrConnectCancelled, ErrConnectInProgress, ErrAlreadyRunning, ErrFriendBusy,
		ErrIdenticalFingerprints, ErrEmptyFingerprint, ErrNoLocalTiebreak, ErrNilPointer,
		ErrRateLimitHit, ErrServerAtCapacity, ErrFingerprintMismatch, ErrNoIdentity,
		session.ErrPeerTooOld, session.ErrPeerBusy, session.ErrPeerEndedPairing} {
		if errors.Is(err, e) {
			return false
		}
	}
	return true
}

// unanswered reports whether the connect in flight is a send's, to the
// friend it waits on, and the time it gave that friend is up.
func (kd *KeibiDrop) unanswered() bool {
	kd.mu.Lock()
	d, p := kd.answerBy, kd.inflight
	kd.mu.Unlock()
	return d != nil && p != nil && p.peerFP == d.peer && !time.Now().Before(d.by)
}

// TransferOffer is what a friend offered: the entries it announced, their
// total and its note, plus how far the pull into the inbox got.
type TransferOffer struct {
	ID       string            `json:"id"`
	From     string            `json:"from"`
	FromName string            `json:"from_name"`
	Count    int               `json:"count"`
	Bytes    int64             `json:"bytes"`
	Note     string            `json:"note,omitempty"`
	Names    []string          `json:"names"`
	At       time.Time         `json:"at"`
	Accepted bool              `json:"accepted"`
	Done     bool              `json:"done"`
	Saved    map[string]string `json:"saved,omitempty"`  // remote name -> path in the inbox
	Failed   map[string]string `json:"failed,omitempty"` // remote name -> why
	pulling  bool              // a pull of this offer runs; under kd.mu
}

// Send shares paths with a saved contact (name or code) as one offer: a knock
// without a session, the connect, the announce, then the TransferOffer. Two
// paths with one base name arrive as "name" and "name (2)".
func (kd *KeibiDrop) Send(contact string, paths []string, note string) error {
	if kd.Incognito || kd.Identity == nil || kd.AddressBook == nil {
		return ErrNoIdentity
	}
	fp, err := kd.ResolveContact(contact)
	if err != nil {
		return err
	}
	c := kd.AddressBook.Lookup(fp)
	if c == nil || c.Blocked() {
		return ErrNotAContact
	}
	logger := kd.logger.With("method", "send", "peer", identity.ShortCode(fp))
	items, total, err := sendItems(paths)
	if err != nil {
		return err
	}
	note = session.CleanPeerName(note)
	files := &KnockFiles{Count: len(items), Bytes: total, Note: note}

	switch {
	case kd.IsRunning() && kd.connectedPeer() == fp:
		// In a session with them already: the offer goes in band.
	case kd.IsRunning():
		return ErrConnectedElsewhere
	default:
		end := kd.beginCall(fp)
		if err := kd.Knock(fp, IntentSend, files); err != nil && !errors.Is(err, ErrNotFound) {
			logger.Warn("Knock before the send failed; connecting anyway", "error", err)
		}
		err := kd.connectAnswering(fp, SendAnswerWait)
		end()
		if err != nil {
			if errors.Is(err, ErrNoAnswer) {
				logger.Info("The friend did not take the send in time", "wait", SendAnswerWait)
				return noAnswerError{name: c.Label()}
			}
			return err
		}
	}

	announced, err := kd.AddFilesAs(items)
	if err != nil {
		return err
	}
	names := make([]string, 0, announced)
	for _, it := range items[:announced] {
		names = append(names, it.Remote)
	}
	id, err := crypto.RandomBytes(8)
	if err != nil {
		return err
	}
	req := &bindings.TransferOfferRequest{
		Id: base64.RawURLEncoding.EncodeToString(id), Count: uint32(announced), Bytes: uint64(total), Note: note, Names: names,
	}
	kd.mu.Lock()
	s := kd.session
	kd.mu.Unlock()
	if s == nil || !s.PeerHas(session.CapSend1) {
		logger.Info("Friend's build takes no offer; the files show as cards there", "count", announced)
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := metadataSend(kd, ctx, req, func(c bindings.KeibiServiceClient, ctx context.Context, r *bindings.TransferOfferRequest) (*bindings.TransferOfferResponse, error) {
		return c.TransferOffer(ctx, r)
	}); err != nil {
		logger.Warn("Offer not delivered; the files are shared as cards", "error", err)
		return nil
	}
	logger.Info("Offer sent", "count", announced, "bytes", total)
	return nil
}

// sendItems stats paths and names each one for the other side: the base
// name, and "name (2).ext" when two share one.
func sendItems(paths []string) ([]LocalAs, int64, error) {
	if len(paths) == 0 {
		return nil, 0, fmt.Errorf("nothing to send")
	}
	items := make([]LocalAs, 0, len(paths))
	used := make(map[string]struct{}, len(paths))
	var total int64
	for _, p := range paths {
		p = filepath.Clean(strings.TrimSpace(p))
		info, err := os.Stat(p)
		if err != nil {
			return nil, 0, err
		}
		if !info.Mode().IsRegular() {
			return nil, 0, fmt.Errorf("%s: not a file", p)
		}
		name := uniqueName(filepath.Base(p), func(n string) bool {
			_, taken := used[strings.ToLower(n)]
			return taken
		})
		used[strings.ToLower(name)] = struct{}{}
		items = append(items, LocalAs{Local: p, Remote: name})
		total += info.Size()
	}
	return items, total, nil
}

// uniqueName returns name, or "name (2).ext", "name (3).ext" and so on until
// taken says no. The rule a Finder or an Explorer applies to a copy.
func uniqueName(name string, taken func(string) bool) string {
	if !taken(name) {
		return name
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 2; ; i++ {
		candidate := fmt.Sprintf("%s (%d)%s", stem, i, ext)
		if !taken(candidate) {
			return candidate
		}
	}
}

// onTransferOffer is the receiving side. A device of mine, a friend with
// AlwaysAccept, or a send already accepted pulls at once; otherwise the
// transfer_offer event waits for AcceptOffer.
func (kd *KeibiDrop) onTransferOffer(req *bindings.TransferOfferRequest) {
	fp := kd.connectedPeer()
	if fp == "" || fp == "TOFU" {
		return
	}
	offer := &TransferOffer{
		ID: req.Id, From: fp, FromName: kd.peerDisplayName(fp), Count: int(req.Count), Bytes: int64(req.Bytes),
		Note: session.CleanPeerName(req.Note), Names: append([]string(nil), req.Names...), At: time.Now(),
		Saved: make(map[string]string), Failed: make(map[string]string),
	}
	kd.mu.Lock()
	kd.offer = offer
	pre := kd.offerPreAccepted != nil && kd.offerPreAccepted[fp]
	delete(kd.offerPreAccepted, fp)
	kd.mu.Unlock()
	logger := kd.logger.With("method", "transfer-offer", "peer", identity.ShortCode(fp))
	if pre || kd.decide(fp, false) == decideAuto {
		logger.Info("Offer accepted by policy; pulling into the inbox", "count", offer.Count)
		if err := kd.AcceptOffer(); err != nil {
			logger.Warn("Pull did not start", "error", err)
		}
		return
	}
	kd.emitEvent(fmt.Sprintf("transfer_offer:%s:%d:%d", fp, offer.Count, offer.Bytes))
}

// preAcceptOffer records that the person said yes to a send before the
// session existed (the knock's request), so the offer pulls by itself.
func (kd *KeibiDrop) preAcceptOffer(fp string) {
	kd.mu.Lock()
	if kd.offerPreAccepted == nil {
		kd.offerPreAccepted = make(map[string]bool)
	}
	kd.offerPreAccepted[fp] = true
	kd.mu.Unlock()
}

// Offer returns the current offer, or nil.
func (kd *KeibiDrop) Offer() *TransferOffer {
	kd.mu.Lock()
	defer kd.mu.Unlock()
	if kd.offer == nil {
		return nil
	}
	cp := *kd.offer
	cp.Names = append([]string(nil), kd.offer.Names...)
	cp.Saved = make(map[string]string, len(kd.offer.Saved))
	for k, v := range kd.offer.Saved {
		cp.Saved[k] = v
	}
	cp.Failed = make(map[string]string, len(kd.offer.Failed))
	for k, v := range kd.offer.Failed {
		cp.Failed[k] = v
	}
	return &cp
}

// AcceptOffer pulls each entry of the offer waiting, whatever its id, into the
// inbox in the background, resumable. It emits transfer_saved:<name>:<path>,
// transfer_failed:<name>:<why>, and transfer_done:<count> at the end.
func (kd *KeibiDrop) AcceptOffer() error {
	return kd.acceptOffer("")
}

// AcceptOfferID is AcceptOffer for the offer id only, so an answer from an old
// notification never takes an offer that came after it.
func (kd *KeibiDrop) AcceptOfferID(id string) error {
	if id == "" {
		return ErrOfferGone
	}
	return kd.acceptOffer(id)
}

// startOfferPull runs the pull of an offer on its own goroutine. A test swaps
// it to hold the pull or to run it in step.
var startOfferPull = seam.New(func(kd *KeibiDrop, offer *TransferOffer) { go kd.pullOffer(offer) })

// acceptOffer starts the pull of the offer waiting, any offer for id "". One
// pull per offer runs at a time; an accept after a failed pull resumes it.
func (kd *KeibiDrop) acceptOffer(id string) error {
	kd.mu.Lock()
	offer := kd.offer
	if offer == nil && id == "" {
		kd.mu.Unlock()
		return ErrNoOffer
	}
	if offer == nil || (id != "" && offer.ID != id) {
		kd.mu.Unlock()
		return ErrOfferGone
	}
	offer.Accepted = true
	kd.mu.Unlock()
	if !kd.IsRunning() {
		return ErrSessionNotEstablished
	}
	kd.mu.Lock()
	running := offer.pulling
	offer.pulling = true
	kd.mu.Unlock()
	if !running {
		startOfferPull.Load()(kd, offer)
	}
	return nil
}

// DeclineOffer drops the current offer. Nothing is sent back; the files stay
// shared as cards and can be saved one by one.
func (kd *KeibiDrop) DeclineOffer() error {
	kd.mu.Lock()
	defer kd.mu.Unlock()
	if kd.offer == nil {
		return ErrNoOffer
	}
	kd.offer = nil
	return nil
}

// DeclineOfferID is DeclineOffer for the offer id only.
func (kd *KeibiDrop) DeclineOfferID(id string) error {
	kd.mu.Lock()
	defer kd.mu.Unlock()
	if kd.offer == nil || id == "" || kd.offer.ID != id {
		return ErrOfferGone
	}
	kd.offer = nil
	return nil
}

// pullOffer pulls the offer's entries, each into its own inbox path.
func (kd *KeibiDrop) pullOffer(offer *TransferOffer) {
	logger := kd.logger.With("method", "accept-offer", "peer", identity.ShortCode(offer.From))
	if err := os.MkdirAll(kd.Inbox, 0o755); err != nil {
		logger.Error("Inbox folder not created", "inbox", kd.Inbox, "error", err)
		kd.mu.Lock()
		offer.pulling = false
		kd.mu.Unlock()
		kd.emitEvent("transfer_failed::" + err.Error())
		return
	}
	saved := 0
	for _, name := range offer.Names {
		kd.mu.Lock()
		target, have := offer.Saved[name]
		kd.mu.Unlock()
		if !have {
			target = kd.inboxTarget(name)
		}
		// PullFile applies the origin's times through the preserve path when
		// preserve_metadata is on; the inbox keeps them in every case, as a
		// copy of a friend's file should.
		err := kd.PullFile(name, target)
		if errors.Is(err, ErrDownloadInProgress) {
			continue
		}
		if err != nil {
			logger.Warn("Entry not pulled", "name", name, "error", err)
			kd.mu.Lock()
			offer.Failed[name] = err.Error()
			if !have {
				offer.Saved[name] = target // keep the chosen path, so a retry resumes into it
			}
			kd.mu.Unlock()
			kd.emitEvent("transfer_failed:" + name + ":" + err.Error())
			continue
		}
		kd.stampOriginTimes(name, target)
		kd.mu.Lock()
		offer.Saved[name] = target
		delete(offer.Failed, name)
		kd.mu.Unlock()
		saved++
		kd.emitEvent("transfer_saved:" + name + ":" + target)
	}
	kd.mu.Lock()
	failed := len(offer.Failed)
	offer.Done = failed == 0
	offer.pulling = false
	kd.mu.Unlock()
	logger.Info("Offer pulled", "saved", saved, "failed", failed)
	if failed == 0 {
		kd.emitEvent(fmt.Sprintf("transfer_done:%d", len(offer.Names)))
	}
}

// stampOriginTimes applies the origin's mode and times to a pulled inbox
// entry when preserve_metadata is off (finalizeDownload did it already when
// it is on).
func (kd *KeibiDrop) stampOriginTimes(name, target string) {
	if kd.PreserveMetadata {
		return
	}
	kd.SyncTracker.RemoteFilesMu.RLock()
	rf, ok := kd.SyncTracker.RemoteFiles[name]
	var mode uint32
	var atime, mtime uint64
	if ok {
		mode, atime, mtime = rf.Mode, rf.Atime, rf.LastEditTime
	}
	kd.SyncTracker.RemoteFilesMu.RUnlock()
	if !ok || mtime == 0 {
		return
	}
	if err := filesystem.ApplyOriginMetadata(target, mode, int64(atime), int64(mtime)); err != nil {
		kd.logger.Debug("Origin times not applied", "method", "accept-offer", "path", target, "error", err)
	}
}

// inboxTarget picks where a pulled entry lands: its base name in the inbox, a
// partial pull of it resumed, else "name (2).ext", never an overwrite. On a
// disk that ignores case, names that differ only by case stay distinct.
func (kd *KeibiDrop) inboxTarget(remoteName string) string {
	base := filepath.Base(filepath.Clean("/" + remoteName))
	if base == "/" || base == "." || base == "" {
		base = "file"
	}
	first := filepath.Join(kd.Inbox, base)
	// On a disk that ignores case, the sidecar found may be another file's
	// (MacBest.txt.kdbitmap for Macbest.txt): resume only a file of this name.
	if _, err := os.Stat(filesystem.BitmapPath(first)); err == nil && sameExactName(first) {
		return first
	}
	foldsCase := foldsCaseDir.Load()(kd.Inbox)
	return filepath.Join(kd.Inbox, uniqueName(base, func(n string) bool {
		if _, err := os.Lstat(filepath.Join(kd.Inbox, n)); err == nil {
			return true
		}
		// On a folder that ignores case, a name that differs only by case is
		// taken too, as in caseFreeTarget. This covers a test that forces
		// folding on Linux.
		if !foldsCase {
			return false
		}
		name, ok := filesystem.DiskExactName(filepath.Join(kd.Inbox, n))
		return ok && name != n
	}))
}

// InboxEntries lists the files in the inbox, newest first, for a surface
// that shows what arrived.
func (kd *KeibiDrop) InboxEntries() []string {
	entries, err := os.ReadDir(kd.Inbox)
	if err != nil {
		return nil
	}
	type ent struct {
		name string
		mod  time.Time
	}
	list := make([]ent, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || strings.HasSuffix(e.Name(), ".kdbitmap") || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		list = append(list, ent{e.Name(), info.ModTime()})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].mod.After(list[j].mod) })
	out := make([]string, len(list))
	for i, e := range list {
		out[i] = e.name
	}
	return out
}
