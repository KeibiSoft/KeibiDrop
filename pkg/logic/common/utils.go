// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

package common

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/KeibiSoft/KeibiDrop/internal/seam"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/pkg/config"
	"github.com/KeibiSoft/KeibiDrop/pkg/crypto"
	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
	"github.com/KeibiSoft/KeibiDrop/pkg/logic/service"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"
)

// deriveRelayAuth derives the relay lookup token (sent as the Bearer header)
// and the registration encryption key from a fingerprint's room password.
// Both register and fetch use this; the relay only ever sees the opaque token.
func deriveRelayAuth(fp string) (lookupToken string, encryptionKey []byte, err error) {
	roomPassword, err := crypto.ExtractRoomPassword(fp)
	if err != nil {
		return "", nil, fmt.Errorf("extract room password: %w", err)
	}
	lookupKey, encryptionKey, err := crypto.DeriveRelayKeys(roomPassword)
	if err != nil {
		return "", nil, fmt.Errorf("derive relay keys: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(lookupKey), encryptionKey, nil
}

// relayURL joins sub onto the configured relay endpoint and parses the result.
func (kd *KeibiDrop) relayURL(sub string) (*url.URL, error) {
	joined, err := url.JoinPath(kd.RelayEndoint.String(), sub)
	if err != nil {
		return nil, fmt.Errorf("join relay path %q: %w", sub, err)
	}
	u, err := url.Parse(joined)
	if err != nil {
		return nil, fmt.Errorf("parse relay url: %w", err)
	}
	return u, nil
}

func (kd *KeibiDrop) registerRoomToRelay() error {
	logger := kd.logger.With("method", "register-room-to-relay")
	// Snapshot under kd.mu: the keepalive goroutine calls this while teardown may nil
	// kd.session and Run's reconnect branch swaps kd.ctx. Lock only for the read to keep
	// the rk.mu -> kd.mu order intact.
	kd.mu.Lock()
	s := kd.session
	ctx := kd.ctx
	kd.mu.Unlock()
	if kd.relayClient == nil || s == nil || s.OwnKeys == nil {
		logger.Warn("Nil pointer deference")
		return ErrNilPointer
	}

	// Learn our reachability before publishing, so the hint is right on the first connect.
	// Cached, so the keepalive's re-registrations do not re-probe.
	kd.ProbeInboundReachability(ctx)

	ownFp := s.OwnFingerprint

	lookupToken, encryptionKey, err := deriveRelayAuth(ownFp)
	if err != nil {
		logger.Error("Failed to derive relay auth", "error", err)
		return err
	}

	pkMap, err := s.OwnKeys.ExportPubKeysAsMap()
	if err != nil {
		logger.Error("Failed to export own keys", "error", err)
		return err
	}

	peerReg := PeerRegistration{
		Fingerprint: ownFp,
		Listen: &ConnectionHint{
			IPv6:           true,
			IP:             kd.LocalIPv6IP,
			Proto:          "tcp",
			Port:           kd.inboundPort,
			InboundBlocked: kd.InboundBlocked(),
		},
		LocalAddrs: GetLocalAddrs(),
		PublicKeys: pkMap,
		Timestamp:  time.Now().UnixNano(),
		MixedLegs:  true,
		Listen4:    kd.listen4Hint(),
		// The same self-description the handshake carries; cleaned the same
		// way.
		Version: session.ProtocolVersion,
		Caps:    session.OwnCaps(),
		Name:    session.CleanPeerName(s.OwnName),
		Kind:    session.CleanPeerKind(s.OwnKind),
	}

	// Serialize and encrypt the registration.
	plaintext, err := json.Marshal(peerReg)
	if err != nil {
		logger.Error("Failed to marshal registration", "error", err)
		return err
	}

	encryptedBlob, err := crypto.Encrypt(encryptionKey, plaintext)
	if err != nil {
		logger.Error("Failed to encrypt registration", "error", err)
		return err
	}

	// Send encrypted blob to relay (relay cannot read contents).
	payload := EncryptedRegistration{
		Blob: base64.RawURLEncoding.EncodeToString(encryptedBlob),
	}

	registerUrl, err := kd.relayURL("register")
	if err != nil {
		logger.Error("Failed to build register url", "error", err)
		return err
	}

	resp, err := PostJSONWithURL(kd.relayClient, registerUrl, map[string]string{"Authorization": "Bearer " + lookupToken}, payload, RegisterErrorMapper)
	if err != nil {
		logger.Error("Failed to register", "error", err)
		// TODO: On the caller of this method; handle the retry logic, and appropriate display of message.
		return err
	}

	// Server reached its limit. Retry in 10 minutes or later.
	if resp.StatusCode == http.StatusServiceUnavailable {
		logger.Warn("Relay server at full capacity retry in 10 minutes")
		return ErrRelayAtFullCapacityRetryLater
	}

	if resp.StatusCode != 200 && resp.StatusCode != 201 {
		logger.Warn("We got a weird status code", "code", resp.StatusCode)
	}

	// The relay may return metadata (bridge hint, tier, load) in the register response.
	var regResp EncryptedRegistration
	if err := json.NewDecoder(resp.Body).Decode(&regResp); err == nil {
		kd.acceptBridgeHint(regResp.Bridge, regResp.Bridges, logger)
		kd.noteBusySignal(regResp.Busy, regResp.Notice)
	}
	_ = resp.Body.Close()

	logger.Info("Success")

	return nil
}

func (kd *KeibiDrop) getRoomFromRelay(outOfBandFingerPrint string) error {
	logger := kd.logger.With("method", "get-room-from-relay")
	// Snapshot under kd.mu; reconnect's RelayLookup calls this while teardown may nil
	// kd.session.
	kd.mu.Lock()
	s := kd.session
	kd.mu.Unlock()
	if kd.relayClient == nil || s == nil || s.OwnKeys == nil {
		logger.Warn("Nil pointer deference")
		return ErrNilPointer
	}

	lookupToken, encryptionKey, err := deriveRelayAuth(outOfBandFingerPrint)
	if err != nil {
		logger.Error("Failed to derive relay auth", "error", err)
		return err
	}

	fetchUrl, err := kd.relayURL("fetch")
	if err != nil {
		logger.Error("Failed to build fetch url", "error", err)
		return err
	}

	resp, err := GetJSONWithURL(kd.relayClient, fetchUrl, map[string]string{"Authorization": "Bearer " + lookupToken}, RegisterErrorMapper)
	if err != nil {
		// The mapper returns the response with the error; close it for connection reuse.
		if resp != nil {
			_ = resp.Body.Close()
		}
		if errors.Is(err, ErrNotFound) {
			// Normal while the peer has not registered yet; the caller logs the wait once.
			logger.Debug("Not found")
			return ErrNotFound
		}
		logger.Error("Failed to fetch", "error", err)
		return err
	}

	if resp.StatusCode != 200 && resp.StatusCode != 201 {
		logger.Warn("We got a weird status code", "code", resp.StatusCode)
	}

	// Decode encrypted response from relay.
	// The response may include relay metadata (bridge hint, tier) alongside the encrypted blob.
	var encResp EncryptedRegistration
	if err := json.NewDecoder(resp.Body).Decode(&encResp); err != nil {
		logger.Error("Failed to decode encrypted response", "error", err)
		return err
	}
	_ = resp.Body.Close()

	// The relay sends both peers the same bridge suggestion.
	kd.acceptBridgeHint(encResp.Bridge, encResp.Bridges, logger)
	kd.noteBusySignal(encResp.Busy, encResp.Notice)

	encryptedBlob, err := base64.RawURLEncoding.DecodeString(encResp.Blob)
	if err != nil {
		logger.Error("Failed to decode blob", "error", err)
		return err
	}

	plaintext, err := crypto.Decrypt(encryptionKey, encryptedBlob)
	if err != nil {
		logger.Error("Failed to decrypt registration", "error", err)
		return err
	}

	peerReg := &PeerRegistration{}
	if err := json.Unmarshal(plaintext, peerReg); err != nil {
		logger.Error("Failed to unmarshal decrypted registration", "error", err)
		return err
	}

	if peerReg.Listen == nil {
		logger.Error("Invalid listen details")
		return ErrInvalidResponse
	}

	if subtle.ConstantTimeCompare([]byte(peerReg.Fingerprint), []byte(outOfBandFingerPrint)) != 1 {
		logger.Warn("Fingerprint mismatch")
		return ErrFingerprintMismatch
	}

	peerKeysMap := make(map[string][]byte)
	for k, v := range peerReg.PublicKeys {
		asByte, err := base64.RawURLEncoding.DecodeString(v)
		if err != nil {
			logger.Error("Failed to decode peer public key", "alg", k, "error", err)
			return err
		}
		peerKeysMap[k] = asByte
	}

	peerKeys, err := crypto.ParsePeerKeys(peerKeysMap)
	if err != nil {
		logger.Error("Failed to parse peer keys", "error", err)
		return err
	}

	err = peerKeys.Validate()
	if err != nil {
		logger.Error("Failed to validate peer keys", "error", err)
		return err
	}

	computedFp, err := peerKeys.Fingerprint()
	if err != nil {
		logger.Error("Failed to compute peer fingerprint", "error", err)
		return err
	}

	if subtle.ConstantTimeCompare([]byte(computedFp), []byte(outOfBandFingerPrint)) != 1 {
		logger.Warn("Fingerprint mismatch")
		return ErrFingerprintMismatch
	}

	s.PeerPubKeys = peerKeys

	// What the creator says about itself, known before any leg is dialed so a
	// prompt can name it. A registration without a version (0.5.0, 0.5.1) says
	// nothing new and leaves what an earlier handshake learned in place.
	if peerReg.Version > 0 {
		s.SetPeerInfo(peerReg.Version, peerReg.Caps, peerReg.Name, peerReg.Kind)
		logger.Info("Peer registration carries its protocol and name", "version", peerReg.Version, "caps", peerReg.Caps, "kind", session.CleanPeerKind(peerReg.Kind))
	}

	// The default listen port, not the outbound one: nothing listens on that.
	if !config.ValidPeerPort(peerReg.Listen.Port) {
		logger.Warn("Peer listen port is out of range, using the default", "provided-port", peerReg.Listen.Port, "default-to", config.InboundPort)
		peerReg.Listen.Port = config.InboundPort
	}

	s.PeerPort = peerReg.Listen.Port
	kd.peerInboundBlocked.Store(peerReg.Listen.InboundBlocked)
	if peerReg.Listen.InboundBlocked {
		logger.Info("Peer advertises a blocked inbound; its direct dial will be skipped")
	}
	kd.peerMixedLegs.Store(peerReg.MixedLegs)
	kd.PeerIPv4IP = ""
	kd.peerInbound4Blocked.Store(false)
	if l4 := peerReg.Listen4; l4 != nil {
		if ip := net.ParseIP(l4.IP); ip != nil && ip.To4() != nil {
			kd.PeerIPv4IP = ip.String()
			kd.peerInbound4Blocked.Store(l4.InboundBlocked)
			logger.Info("Peer advertises an IPv4 address", "ip", kd.PeerIPv4IP, "inbound_blocked", l4.InboundBlocked)
		}
	}
	if kd.dialablePeerIPv6(peerReg.Listen.IP) {
		kd.PeerIPv6IP = peerReg.Listen.IP
	} else if peerReg.Listen.IP != "" {
		logger.Info("Peer advertises an IPv6 address this host cannot dial; skipping the IPv6 dial", "got", peerReg.Listen.IP)
	}

	// Store peer's local addresses for LAN discovery.
	kd.PeerLocalAddrs = peerReg.LocalAddrs
	if len(kd.PeerLocalAddrs) > 0 {
		logger.Info("Peer has local addresses", "addrs", kd.PeerLocalAddrs)
	}

	logger.Info("Success")

	return nil
}

// PeerProtocol reports what the peer declared in its registration or handshake:
// protocol version (1 for 0.5.0 and 0.5.1), caps, name and kind. All are zero
// before either was read.
func (kd *KeibiDrop) PeerProtocol() (version int, caps []string, name, kind string) {
	kd.mu.Lock()
	s := kd.session
	kd.mu.Unlock()
	if s == nil {
		return 0, nil, "", ""
	}
	return s.PeerInfo()
}

// dialablePeerIPv6 reports whether ipStr is a peer IPv6 address this host can
// dial. A link-local address without a zone reaches no host, and a loopback
// address reaches this one, so both are skipped. Peers up to 0.4.8 advertise one
// of them when they have no global IPv6 (BUGS 35). The exception is a loopback
// peer while this host advertises loopback too: tests run both peers on ::1.
func (kd *KeibiDrop) dialablePeerIPv6(ipStr string) bool {
	ip := net.ParseIP(ipStr)
	if ip == nil || ip.To4() != nil || ip.IsLinkLocalUnicast() {
		return false
	}
	if ip.IsLoopback() {
		own := net.ParseIP(kd.LocalIPv6IP)
		return own != nil && own.IsLoopback()
	}
	return true
}

//

// refreshAttrFromDisk refreshes req.Attr's Size/ModTime from disk before a debounced notify is
// sent (the queued size may be stale). A file gone at flush time is kept, not dropped.
func refreshAttrFromDisk(req *bindings.NotifyRequest, downloadFolder string) {
	if req.Attr == nil {
		return
	}
	info, err := os.Lstat(filepath.Join(downloadFolder, req.Path))
	if err != nil {
		// File gone at flush: it either flickered (rename/replace) during the debounce or is a
		// true transient. Keep the ADD with the attr captured at enqueue rather than drop, which
		// would lose real files that merely flickered; a true phantom is harmless (the peer's
		// on-demand Read returns EOF for a gone remote file).
		return
	}
	req.Attr.Size = info.Size()
	// Never regress the announced mtime. The enqueue-time stamp is the
	// writer's identity: Write raises stat with the Go clock AFTER the pwrite
	// lands, so the disk mtime is always slightly older. Announcing the older
	// disk time made near-simultaneous writers mutually reject each other's
	// announce and diverge forever (both identities above both announces).
	// Disk wins only when genuinely newer (append after release).
	if diskM := uint64(info.ModTime().UnixNano()); diskM > req.Attr.ModificationTime {
		req.Attr.ModificationTime = diskM
	}
}

// retargetPendingAdd points a queued temp ADD at the path a RENAME moved the
// temp to, so it describes the swapped version: the rename's declared base
// (the temp's own base, -1 for a fresh working copy, does not describe the
// swap) and the rename's Attr, so the version goes out with ONE stamp. With
// its own Attr the ADD carried the Go-clock stamp Write took after the
// pwrite, above the RENAME's disk stamp by up to a kernel tick, and the
// receiver reset its bitmap a second time for bytes it already had (gap C,
// 2026-10-01). The Attr is copied: the RENAME request is sent on its own and
// the flush-time refresh writes into the ADD's.
func retargetPendingAdd(add, ren *bindings.NotifyRequest) {
	add.Path = ren.Path
	add.BaseMtimeNs = ren.BaseMtimeNs
	if ren.Attr == nil {
		return
	}
	add.Attr = &bindings.Attr{
		Dev:              ren.Attr.Dev,
		Ino:              ren.Attr.Ino,
		Mode:             ren.Attr.Mode,
		Size:             ren.Attr.Size,
		AccessTime:       ren.Attr.AccessTime,
		ModificationTime: ren.Attr.ModificationTime,
		ChangeTime:       ren.Attr.ChangeTime,
		BirthTime:        ren.Attr.BirthTime,
		Flags:            ren.Attr.Flags,
	}
}

// notifyRetryWait is the longest pause before a change that met a link that is
// down goes out again. A reconnect ends the pause at once.
var notifyRetryWait = seam.New(time.Second)

// isDebouncedNotify reports whether a notify type is per-path debounced (ADD_FILE/EDIT_FILE).
// Everything else is sent immediately and is what pendingNotifies tracks.
func isDebouncedNotify(t bindings.NotifyType) bool {
	return t == bindings.NotifyType_ADD_FILE || t == bindings.NotifyType_EDIT_FILE
}

// skipPeerSync reports whether a local change is never sent: macOS metadata
// (.DS_Store, AppleDouble "._" files, .fseventsd) and host-local files
// (service.IsHostLocal).
func skipPeerSync(path string) bool {
	base := filepath.Base(path)
	return base == ".DS_Store" || base == ".fseventsd" || strings.HasPrefix(base, "._") ||
		strings.Contains("/"+path, "/.fseventsd/") || service.IsHostLocal(path)
}

// countImmediateNotifies returns how many entries in a flush batch are the immediate
// REMOVE/RENAME/ADD_DIR kind that pendingNotifies counts, to balance the per-event increment.
func countImmediateNotifies(batch []*bindings.NotifyRequest) int64 {
	var n int64
	for _, r := range batch {
		if !isDebouncedNotify(r.Type) {
			n++
		}
	}
	return n
}

// cancelRemoveOnLocalContent cancels a buffered peer REMOVE when a local
// event lands new content at path (add/edit/rename destination). Without
// this, the 1000ms remove window deletes the fresh local bytes.
func (kd *KeibiDrop) cancelRemoveOnLocalContent(action types.FileAction, path string) {
	switch action {
	case types.AddFile, types.EditFile, types.RenameFile:
	default:
		return
	}
	kd.mu.Lock()
	svc := kd.KDSvc
	kd.mu.Unlock()
	if svc != nil {
		svc.CancelPendingRemove(path)
	}
}

// publishFS sets kd.FS under kd.mu. setupFilesystem calls it once; the
// conflict-sibling re-announce, which InitConnectionResilience starts before
// it, reads the field under the same lock.
func (kd *KeibiDrop) publishFS(fs *filesystem.FS) {
	kd.mu.Lock()
	kd.FS = fs
	kd.mu.Unlock()
}

func (kd *KeibiDrop) setupFilesystem(logger *slog.Logger, ready chan struct{}) error {
	if kd.session == nil || kd.session.GRPCClient == nil {
		logger.Warn("Session or gRPC client not initialized")
		return ErrNilPointer
	}

	fs := kd.FS
	if fs == nil {
		fs = filesystem.NewFS(logger)
		kd.wireFS(fs)
		kd.publishFS(fs)
		kd.scopeTeleportToFriend(fs) // finishConnect found no folder yet
	}

	// Set collab sync options.
	fs.PrefetchOnOpen = kd.PrefetchOnOpen
	fs.PushOnWrite = kd.PushOnWrite
	fs.AutoCache = kd.AutoCache // live_collab → macFUSE auto_cache (set before Mount)
	fs.PrefetchAutoMB = kd.PrefetchAutoMB
	fs.ReadAheadWindowMB = kd.ReadAheadWindowMB
	fs.MountReadOnly = kd.MountReadOnly
	fs.PreserveMetadata = kd.PreserveMetadata

	// Tie rank: the higher fingerprint wins an exact stamp tie. Set here
	// because both sides run setupFilesystem after their handshake.
	kd.mu.Lock()
	sess := kd.session
	kd.mu.Unlock()
	friend := ""
	if sess != nil {
		friend = sess.PeerFingerprint()
	}
	if sess != nil && sess.OwnFingerprint != "" && sess.PeerFingerprint() != "" {
		fs.SetTieBreakPeerWins(sess.PeerFingerprint() > sess.OwnFingerprint)
	}

	// Notification worker with per-path debounce and batching. Without debounce, a multi-write
	// download (e.g. LFS writing a 420MB file) triggers ADD_FILE repeatedly and the peer
	// restarts prefetch each time. ADD_FILE/EDIT_FILE are debounced per path on a 200ms timer;
	// RENAME/REMOVE/ADD_DIR are sent immediately.
	// 8x headroom for git-clone bursts (~1-1.5 events/file). The worker and the
	// OnLocalChange closure capture the channel and the session context as
	// locals: a reconnect runs setupFilesystem again, and a worker that reads
	// the kd fields would race the next session's setup and outlive its own.
	notifyCh := make(chan *bindings.NotifyRequest, 16384)
	workerDone := make(chan struct{})
	kd.mu.Lock()
	kd.notifyCh, kd.notifyDone = notifyCh, workerDone
	ctx := kd.ctx
	kd.mu.Unlock()
	var batchSeq atomic.Uint64
	// keepQueued keeps the changes still in the queue at the end of the session
	// for the next one with this friend.
	keepQueued := func() {
		for {
			select {
			case req, ok := <-notifyCh:
				if !ok {
					return
				}
				if req.Type != cancelPendingSentinel && !skipPeerSync(req.Path) {
					kd.keepForFriend(friend, req)
				}
			default:
				return
			}
		}
	}
	go func() {
		defer close(workerDone)
		// Per-path debounce state.
		type pendingNotify struct {
			req      *bindings.NotifyRequest
			deadline time.Time // send after this time
			// fresh: the entry began with an event of a file the friend
			// cannot know (types.FileEvent.Fresh), and nothing of the path
			// has left since.
			fresh bool
		}
		pending := make(map[string]*pendingNotify)          // path → latest ADD_FILE
		immediate := make([]*bindings.NotifyRequest, 0, 64) // RENAME/REMOVE/ADD_DIR
		// unsentDirs: the fresh ADD_DIRs still in immediate (a folder made here
		// from nothing), so that its removal before the flush drops both.
		unsentDirs := make(map[string]*bindings.NotifyRequest)
		ticker := time.NewTicker(100 * time.Millisecond) // check deadlines
		defer ticker.Stop()

		// After a send met a link that is down, the next one waits for the lanes
		// to change, or for notifyRetryWait.
		var downGen uint64
		var retryAt time.Time
		linkDown := func() bool { return kd.laneGen.Load() == downGen && time.Now().Before(retryAt) }

		// flush sends a batch. It returns what the link did not carry.
		flush := func(batch []*bindings.NotifyRequest) (left []*bindings.NotifyRequest) {
			if len(batch) == 0 {
				return nil
			}
			// What left the worker's hands clears its immediate REMOVE/RENAME events
			// from pendingNotifies on every return path so the counter can't leak.
			defer func() { kd.pendingNotifies.Add(-countImmediateNotifies(batch[:len(batch)-len(left)])) }()
			// Send nothing during teardown: the conns are dying and the next session's
			// setup rewrites the fields a send would read. The deferred balance still runs.
			if ctx.Err() != nil {
				return batch
			}
			// Snapshot the session under kd.mu: teardown rewrites kd.session concurrently and
			// this worker never took kd.mu, so a bare read would race. The RPCs below route
			// over the QUIC metadata channel when up and fall back to TCP.
			kd.mu.Lock()
			s := kd.session
			kd.mu.Unlock()
			if s == nil || s.GRPCClient == nil {
				return batch
			}
			gen := kd.laneGen.Load()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			_, err := kd.sendBatchNotify(ctx, &bindings.BatchNotifyRequest{
				Notifications: batch,
				Seq:           batchSeq.Add(1),
				Timestamp:     uint64(time.Now().UnixNano()),
			})
			cancel()
			if err != nil {
				// A read-only share refuses the whole batch, so the per-item
				// retry cannot succeed. These bytes stay local and hide the peer's.
				if status.Code(err) == codes.PermissionDenied {
					// Count only paths a user made. OS sidecar files inflate it.
					refused := make([]string, 0, len(batch))
					for _, req := range batch {
						if !service.IsInternalPath(req.Path) {
							refused = append(refused, req.Path)
						}
					}
					if len(refused) == 0 {
						return nil
					}
					kd.peerRefusedWrites.Add(uint64(len(refused)))
					logger.Warn("Peer refused local changes: its share is read-only",
						"count", len(refused), "first-path", refused[0])
					if kd.OnEvent != nil {
						kd.OnEvent("peer_refused_write:" + refused[0])
					}
					return nil
				}
				// One by one, up to the first that meets a link that is down. A
				// batch that only took too long can still get through this way.
				sent := 0
				if !isLaneFailure(err) || status.Code(err) == codes.DeadlineExceeded {
					logger.Error("BatchNotify failed, falling back to individual", "count", len(batch), "error", err)
					for ; sent < len(batch); sent++ {
						ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
						_, err := kd.sendNotify(ctx2, batch[sent])
						cancel2()
						if err != nil && isLaneFailure(err) {
							break
						}
					}
				}
				left = batch[sent:]
				if len(left) > 0 {
					if retryAt.IsZero() {
						logger.Info("The link is down: changes wait for it", "count", len(left), "error", err)
					}
					downGen, retryAt = gen, time.Now().Add(notifyRetryWait.Load())
				}
			}
			if len(left) == 0 {
				retryAt = time.Time{}
			}
			// What went out is what the friend heard; a friend that restarts
			// during the session hears it again (friend_restart.go).
			kd.noteSentLocalChanges(batch[:len(batch)-len(left)])
			return left
		}

		// keep takes back what the link did not carry, for the next flush. A
		// newer change of the same path takes its place.
		keep := func(left []*bindings.NotifyRequest) {
			for _, req := range left {
				if isDebouncedNotify(req.Type) {
					pending[req.Path] = &pendingNotify{req: req, deadline: time.Now()}
				} else {
					immediate = append(immediate, req)
				}
			}
		}

		// leave ends the worker with the session. What did not go out is offered
		// at the next session with this friend: a file saved in the moment the
		// friend left never reached it (2026-12-30).
		leave := func() {
			kd.pendingNotifies.Add(-countImmediateNotifies(immediate))
			for _, p := range pending {
				kd.keepForFriend(friend, p.req)
			}
			for _, req := range immediate {
				kd.keepForFriend(friend, req)
			}
			keepQueued()
		}

		for {
			// Exit promptly on teardown even when requests keep arriving: the
			// inner select picks a ready case at random, so this check alone
			// bounds the post-cancel work to one iteration.
			select {
			case <-ctx.Done():
				leave()
				return
			default:
			}
			select {
			case <-ctx.Done():
				leave()
				return
			case req, ok := <-notifyCh:
				if !ok {
					// Channel closed: flush everything buffered. Immediate REMOVE/RENAME/ADD_DIR
					// first (so buffered deletes aren't dropped and their counts are balanced),
					// then the debounced ADD_FILE map. A REMOVE already cleared any pending ADD.
					remaining := make([]*bindings.NotifyRequest, 0, len(immediate)+len(pending))
					remaining = append(remaining, immediate...)
					for _, p := range pending {
						// Same superseded-by-acceptance guard as the ticker flush.
						if p.req.Type == bindings.NotifyType_ADD_FILE &&
							kd.FS != nil && kd.FS.Root() != nil &&
							kd.FS.Root().PendingAnnounceSuperseded(p.req.Path) {
							continue
						}
						if kd.FS != nil && kd.FS.Root() != nil {
							refreshAttrFromDisk(p.req, kd.FS.Root().LocalDownloadFolder)
						}
						remaining = append(remaining, p.req)
					}
					flush(remaining)
					return
				}

				// The worker-local marks: what the friend can know of the path.
				fresh, unsent := req.Type&markFresh != 0, req.Type&markUnsent != 0
				req.Type &^= markFresh | markUnsent

				if skipPeerSync(req.Path) {
					continue
				}

				// Count REMOVE/RENAME/ADD_DIR (immediate, non-replayed kinds) on accept so a
				// proactive rekey defers until they're delivered. Balanced by flush.
				if !isDebouncedNotify(req.Type) {
					kd.pendingNotifies.Add(1)
				}

				switch req.Type {
				case cancelPendingSentinel:
					// Local-only: an acceptance replaced this path's content, so
					// a queued announce describes dead bytes. Never sent.
					delete(pending, req.Path)
					continue
				case bindings.NotifyType_ADD_FILE, bindings.NotifyType_EDIT_FILE:
					// Per-path debounce: update pending and reset deadline.
					// Only send when the path is stable for 200ms. An entry
					// keeps the freshness its first event gave it: nothing of
					// the path leaves before its flush.
					if p := pending[req.Path]; p != nil {
						fresh = p.fresh
					}
					pending[req.Path] = &pendingNotify{
						req:      req,
						deadline: time.Now().Add(200 * time.Millisecond),
						fresh:    fresh,
					}
				case bindings.NotifyType_RENAME_FILE, bindings.NotifyType_RENAME_DIR:
					// RENAME: send at the next tick. Re-target any pending ADD_FILE for the old
					// path to the new path so the peer still downloads the content.
					if old, exists := pending[req.OldPath]; exists {
						delete(pending, req.OldPath)
						retargetPendingAdd(old.req, req)
						old.fresh = false // the new name can be one the friend knows
						pending[req.Path] = old
					}
					delete(unsentDirs, req.OldPath) // the rename needs its source folder
					immediate = append(immediate, req)
				default:
					// A file the friend never heard of, created (and maybe
					// changed) and deleted inside the window: nothing goes out,
					// the delete included.
					if req.Type == bindings.NotifyType_REMOVE_FILE && fresh {
						if p := pending[req.Path]; (p != nil && p.fresh) || (p == nil && unsent) {
							delete(pending, req.Path)
							kd.pendingNotifies.Add(-1) // counted on accept above
							logger.Debug("Unsent file deleted: nothing sent", "path", req.Path)
							continue
						}
					}
					// The same for a folder made here and removed before its
					// ADD_DIR left.
					if req.Type == bindings.NotifyType_REMOVE_DIR {
						if add := unsentDirs[req.Path]; add != nil && fresh {
							immediate = dropRequest(immediate, add)
							delete(unsentDirs, req.Path)
							kd.pendingNotifies.Add(-2) // the ADD_DIR and this, counted on accept
							logger.Debug("Unsent folder removed: nothing sent", "path", req.Path)
							continue
						}
						delete(unsentDirs, req.Path)
					}
					if req.Type == bindings.NotifyType_ADD_DIR && fresh {
						unsentDirs[req.Path] = req
					}
					// REMOVE, ADD_DIR, REMOVE_DIR, DISCONNECT: send immediately. On
					// create-then-delete in the debounce window, drop the pending ADD.
					if req.Type == bindings.NotifyType_REMOVE_FILE || req.Type == bindings.NotifyType_REMOVE_DIR {
						delete(pending, req.Path)
					}
					immediate = append(immediate, req)
				}

				// Flush immediate notifications if enough accumulated.
				if len(immediate) >= 32 && !linkDown() {
					batch := immediate
					immediate = make([]*bindings.NotifyRequest, 0, 64)
					clear(unsentDirs)
					keep(flush(batch))
				}

			case <-ticker.C:
				if linkDown() {
					continue
				}
				// Check for expired debounce deadlines.
				now := time.Now()
				ready := make([]*bindings.NotifyRequest, 0, 16)
				for path, p := range pending {
					if now.After(p.deadline) {
						// An acceptance can land after this ADD was queued but
						// before its flush: the queued announce then describes
						// the PEER'S bytes and would bounce them back as a
						// newer edit. CancelPendingNotify usually wins this
						// race; the state check closes it when it does not.
						if p.req.Type == bindings.NotifyType_ADD_FILE &&
							kd.FS != nil && kd.FS.Root() != nil &&
							kd.FS.Root().PendingAnnounceSuperseded(p.req.Path) {
							delete(pending, path)
							continue
						}
						if kd.FS != nil && kd.FS.Root() != nil {
							refreshAttrFromDisk(p.req, kd.FS.Root().LocalDownloadFolder)
						}
						ready = append(ready, p.req)
						delete(pending, path)
					}
				}
				// Also flush any accumulated immediate notifications.
				if len(immediate) > 0 {
					ready = append(ready, immediate...)
					immediate = immediate[:0]
					clear(unsentDirs)
				}
				keep(flush(ready))
			}
		}
	}()

	fs.OnLocalChange = func(event types.FileEvent) {
		// A local write/rename supersedes any buffered peer REMOVE for the path.
		kd.cancelRemoveOnLocalContent(event.Action, event.Path)
		// The tracker follows a rename or delete here, with or without a session.
		kd.followLocalMove(event)

		// Snapshot under kd.mu; teardown rewrites kd.session on another goroutine.
		kd.mu.Lock()
		s := kd.session
		kd.mu.Unlock()
		if s == nil || s.GRPCClient == nil {
			// No session carries it: the next one with the friend offers it.
			if event.Action != types.CancelPendingNotify {
				kd.noteWhileAway(event)
			}
			return
		}
		if event.Action == types.AddFile || event.Action == types.EditFile || event.Action == types.RenameFile {
			kd.teleportSent.name(event.Path)
		}

		req := &bindings.NotifyRequest{
			Type:        bindings.NotifyType(event.Action), // #nosec G115 -- action values are small enums
			Path:        event.Path,
			OldPath:     event.OldPath, // For RENAME operations.
			BaseMtimeNs: event.BaseMtimeNs,
		}
		if event.Action == types.CancelPendingNotify {
			req.Type = cancelPendingSentinel
		}
		if event.Fresh {
			req.Type |= markFresh
		}
		if event.Unannounced {
			req.Type |= markUnsent
		}

		// Attr may be nil for removal events.
		if event.Attr != nil {
			req.Attr = &bindings.Attr{
				Dev:              event.Attr.Dev,
				Ino:              event.Attr.Ino,
				Mode:             event.Attr.Mode,
				Size:             event.Attr.Size,
				AccessTime:       event.Attr.AccessTime,
				ModificationTime: event.Attr.ModificationTime,
				ChangeTime:       event.Attr.ChangeTime,
				BirthTime:        event.Attr.BirthTime,
				Flags:            event.Attr.Flags,
			}
			// logger.Info(">>> SENDING NOTIFICATION TO PEER",
			// 	"path", event.Path,
			// 	"action", event.Action,
			// 	"size", event.Attr.Size)
		}

		// Non-blocking send to notification channel.
		// If the channel is full (16384 pending), drop the notification
		// rather than blocking the FUSE handler.
		select {
		case notifyCh <- req:
			logger.Debug("Local change queued", "action", event.Action, "path", event.Path)
		default:
			logger.Warn("Notification queue full, dropping", "path", event.Path)
		}
		if ctx.Err() != nil {
			keepQueued() // the session ended meanwhile, and its worker with it
		}
	}

	fs.OpenStreamProvider = kd.openStreamProvider

	fs.RefreshCallbacks()

	if ready != nil {
		kd.filesystemReadyOnce.Do(func() {
			close(ready)
		})
	}

	return nil
}

// wireFS gives a new FS the session's callbacks, at mount and at a setup that
// finds none.
func (kd *KeibiDrop) wireFS(fs *filesystem.FS) {
	fs.OnRootReady = func() {
		kd.mu.Lock()
		s := kd.session
		kd.mu.Unlock()
		if s != nil {
			kd.restoreAwayEdits(s.PeerFingerprint())
		}
		kd.BackfillRemoteFilesIntoFS() // Announces that beat the mount sit in the tracker.
	}
	fs.OnSlowFetch = kd.noteSlowFetch
	fs.LinkRTT = kd.linkRTT
	fs.OnLowDisk = kd.noteLowDisk
	fs.OnCaseClash = kd.noteCaseClash
	fs.LaneGen = &kd.laneGen
}

// quicReadsOff keeps on-demand reads on TCP with a direct QUIC lane up (see openStreamProvider).
var quicReadsOff = os.Getenv("KEIBIDROP_QUIC_READS") == "0"

// quicReadsMinRTT is the round trip from which a cache miss rides the QUIC
// lane. Nearer, quic-go's cost per packet on macOS and Windows dominates;
// farther, a miss on TCP waits behind read-ahead bytes.
const quicReadsMinRTT = 15 * time.Millisecond

// readRoute is how a stream provider routes the reads a blocked reader waits on.
type readRoute int

const (
	readsOnTCP      readRoute = iota // TCP alone: no direct lane, or reads kept off it
	readsOnQUIC                      // QUIC first, TCP the fallback: a far link
	readsOnTCPSpare                  // TCP first, QUIC the fallback: a near link
)

// routeReads picks the route: a direct lane that is up and not switched off
// carries the misses when the link is far or its round trip unknown, and is
// the fallback when the link is near.
func routeReads(laneUp, relayed, off bool, rtt time.Duration) readRoute {
	if !laneUp || relayed || off {
		return readsOnTCP
	}
	if rtt == 0 || rtt >= quicReadsMinRTT {
		return readsOnQUIC
	}
	return readsOnTCPSpare
}

// openStreamProvider is the FUSE OpenStreamProvider callback. It snapshots the session under
// kd.mu and returns nil if the session (or its gRPC client) is gone, so a goroutine waking from
// PrefetchSem during teardown can't deref a nil session. Callers handle the nil return.
func (kd *KeibiDrop) openStreamProvider() types.FileStreamProvider {
	kd.mu.Lock()
	s := kd.session
	qcc := kd.quicControlClient
	relayed := strings.HasPrefix(kd.quicPeerAddr, relayAddrPrefix)
	kd.mu.Unlock()
	if s == nil || s.GRPCClient == nil {
		return nil
	}
	// With a DIRECT QUIC control channel up, split the predicted traffic (StreamFile
	// prefetch and the read-ahead window, StreamPool.ReadAtBulk) on TCP from the
	// reads a blocked reader waits on and chunk hashes on QUIC: a cache miss must
	// not queue behind bulk bytes on a congested wire (designed and measured in
	// 0.4.0, 512 KiB miss reads at p50 about 7 ms under bulk). Providers are per
	// open, so a later channel is picked up. A relayed lane carries control only: a
	// 16 MiB read through the UDP relay starved the 2 s heartbeat ping, the lane was
	// demoted mid-read, and the first block of every session cost 4 to 8 s
	// (2026-09-06). KEIBIDROP_QUIC_READS=0 keeps every read on TCP with the lane up,
	// for A/B: on an uncongested direct leg from an Intel Mac the lane moved bulk
	// bytes slower than TCP (BUGS 28), which is why the window no longer rides it.
	switch routeReads(qcc != nil, relayed, quicReadsOff, kd.linkRTT()) {
	case readsOnQUIC:
		return NewImplStreamProviderDual(s.GRPCClient, bindings.NewKeibiServiceClient(qcc)).WithFetchHook(kd.noteFetch)
	case readsOnTCPSpare:
		// A near link reads on TCP; the direct lane carries the reads while TCP is down.
		return NewImplStreamProviderSpare(s.GRPCClient, bindings.NewKeibiServiceClient(qcc)).WithFetchHook(kd.noteFetch)
	}
	return NewImplStreamProvider(s.GRPCClient).WithFetchHook(kd.noteFetch)
}

// connectGRPCClientWithRetry waits until the gRPC server is ready and then creates the client.
// timeout is the maximum total wait duration.
func (kd *KeibiDrop) connectGRPCClientWithRetry(timeout time.Duration) error {
	logger := kd.logger.With("method", "connect-grpc-retry")
	deadline := time.Now().Add(timeout)

	for {
		if time.Now().After(deadline) {
			return fmt.Errorf("timeout connecting to grpc server")
		}

		// Snapshot kd.session under kd.mu (teardown nils it concurrently); this runs on
		// the reconnect goroutine.
		kd.mu.Lock()
		s := kd.session
		kd.mu.Unlock()
		// only try if the outbound connection is available
		if outboundConn := s.OutboundConn(); s != nil && outboundConn != nil {
			// outboundConn is snapshotted under socketsMu, so the dialer closure is
			// safe even if kd.session is nil'd later by the Stop handler.
			dialer := oneShotDialer(outboundConn)

			conn, err := grpc.Dial( //nolint:staticcheck // SA1019: custom dialer over hijacked conn
				"keibipipe",
				append([]grpc.DialOption{
					grpc.WithContextDialer(dialer),
					grpc.WithTransportCredentials(insecure.NewCredentials()),
				}, kdDialOptions()...)...,
			)
			if err != nil {
				logger.Debug("grpc dial attempt failed, retrying", "err", err)
			} else {
				newClient := bindings.NewKeibiServiceClient(conn)
				// Publish the client stack under kd.mu, gated on tearingDown: a reconnect
				// finishing after teardown must not resurrect it. The session's
				// copy too: rpcSession reads it under kd.mu from the watcher
				// goroutines.
				kd.mu.Lock()
				if kd.tearingDown.Load() {
					kd.mu.Unlock()
					_ = conn.Close()
					return fmt.Errorf("connect grpc client: shutting down")
				}
				s.GRPCClient = newClient
				kd.grpcClientConn = conn
				kd.KDClient = newClient
				kd.mu.Unlock()
				kd.laneGen.Add(1)
				logger.Info("connected to grpc server")
				return nil
			}
		}

		time.Sleep(100 * time.Millisecond) // short retry delay
	}
}

// grpcDisconnectGraceDelay is the wait between a peer's Notify(DISCONNECT) arriving and our own
// context cancellation. The DISCONNECT handler returns a response on the same gRPC server we
// then tear down; without this wait the teardown races the response write and crashes the
// server or leaks the Serve()/ClientConn goroutines. Declared as var so tests can shrink it.
var grpcDisconnectGraceDelay = seam.New(250 * time.Millisecond)

// dropRequest removes r (by identity) from list and keeps the order.
func dropRequest(list []*bindings.NotifyRequest, r *bindings.NotifyRequest) []*bindings.NotifyRequest {
	for i, x := range list {
		if x == r {
			return append(list[:i], list[i+1:]...)
		}
	}
	return list
}

// cancelPendingSentinel marks a worker-local request (drop the queued
// ADD/EDIT for the path). Outside every proto value; never serialized.
const cancelPendingSentinel bindings.NotifyType = 999

// markFresh and markUnsent carry types.FileEvent.Fresh and Unannounced on a
// queued request's Type, from OnLocalChange to the notify worker. Outside every
// proto value; the worker strips them before it stores or sends the request.
const (
	markFresh  bindings.NotifyType = 1 << 16
	markUnsent bindings.NotifyType = 1 << 17
)

// handleNotifyDisconnect runs the post-DISCONNECT teardown: clear the FUSE view (keeping the
// mount alive for reconnect), then sleep the grace window so the in-flight DISCONNECT response
// flushes before we cancel the context. Must run in a goroutine separate from the gRPC handler,
// which is still writing the response when this runs.
func (kd *KeibiDrop) handleNotifyDisconnect() {
	// This session's cancel: the front end can end it first and start the next one
	// before the grace window is over.
	kd.mu.Lock()
	cancel := kd.Cancel
	kd.mu.Unlock()
	kd.peerSaidGoodbye.Store(true)
	kd.peerLeaving.Store(true)
	if kd.FS != nil {
		// Keep the FUSE mount alive across the disconnect: cgofuse allows only one mount per
		// process, so a remount on reconnect is fragile. CancelInFlight cancels in-flight reads
		// but preserves the peer's file view, so a same-peer reconnect finds its files with no
		// re-fetch; a different peer drops them at its next handshake. Full Unmount is on app exit.
		kd.FS.CancelInFlight()
	}
	time.Sleep(grpcDisconnectGraceDelay.Load())
	kd.endSession(cancel)
}

// kdServerKeepalive is the keepalive of both gRPC servers. The inbound server
// pings an idle client, so a browser peer (no client pings) survives a bridge
// that reaps silent conns after 120 s. A ping goes out only after Time with
// nothing read, so a transfer never pings. Timeout stays above the browser's
// 20 s, so a stalled link is not cut here first. A var: tests shrink Time.
var kdServerKeepalive = seam.New(keepalive.ServerParameters{Time: 45 * time.Second, Timeout: 60 * time.Second})

// kdServerKeepalivePolicy accepts a client that pings every 30 s or slower with
// no stream open, so a browser that adds client pings is not sent GOAWAY.
var kdServerKeepalivePolicy = keepalive.EnforcementPolicy{MinTime: 30 * time.Second, PermitWithoutStream: true}

// kdServerOptions is the single source of the tuned gRPC server options. The TCP server and
// the QUIC control server both use it, so the two transports can't drift apart.
func kdServerOptions() []grpc.ServerOption {
	return []grpc.ServerOption{
		grpc.MaxRecvMsgSize(config.GRPCMaxMsgSize),
		grpc.MaxSendMsgSize(config.GRPCMaxMsgSize),
		grpc.InitialWindowSize(config.GRPCWindowSize),
		grpc.InitialConnWindowSize(config.GRPCWindowSize),
		grpc.WriteBufferSize(config.GRPCIOBufferSize),
		grpc.ReadBufferSize(config.GRPCIOBufferSize),
		grpc.KeepaliveParams(kdServerKeepalive.Load()),
		grpc.KeepaliveEnforcementPolicy(kdServerKeepalivePolicy),
	}
}

// kdDialOptions is the client-side counterpart of kdServerOptions. Per-channel options
// (dialer, credentials) are the caller's; everything tuned lives here once.
func kdDialOptions() []grpc.DialOption {
	return []grpc.DialOption{
		grpc.WithDefaultCallOptions(
			grpc.MaxCallRecvMsgSize(config.GRPCMaxMsgSize),
			grpc.MaxCallSendMsgSize(config.GRPCMaxMsgSize),
		),
		grpc.WithInitialWindowSize(config.GRPCWindowSize),
		grpc.WithInitialConnWindowSize(config.GRPCWindowSize),
		grpc.WithWriteBufferSize(config.GRPCIOBufferSize),
		grpc.WithReadBufferSize(config.GRPCIOBufferSize),
	}
}

func (kd *KeibiDrop) startGRPCServer() error {
	// Snapshot kd.session under kd.mu: onReconnected spawns this as a goroutine, so
	// teardown can nil kd.session concurrently. Use the local for every deref below.
	kd.mu.Lock()
	s := kd.session
	kd.mu.Unlock()
	if s == nil || s.Session == nil {
		return ErrInvalidSession
	}
	inboundConn := s.InboundConn()
	s.GRPCListener = inboundConn

	grpcServer := grpc.NewServer(kdServerOptions()...)

	ln := NewSingleConnListener(inboundConn)

	// The shared-file watcher reads this connection's tracker.
	kd.shareTracker.Store(kd.SyncTracker)
	svc := &service.KeibidropServiceImpl{
		Session:       s,
		Logger:        kd.logger.With("component", "keibidrop-server"),
		SyncTracker:   kd.SyncTracker,
		OnEvent:       kd.OnEvent,
		OnDisconnect:  kd.handleNotifyDisconnect,
		ShareReadOnly: kd.ShareReadOnly,
		// A friend's transfer offer (0.6.0): the engine applies the trust
		// policy.
		OnTransferOffer: kd.onTransferOffer,
		// The friend opened a no-FUSE shared file: check it for edits.
		OnSharedFileRead: kd.KickShareCheck,
		// What the handlers may pack for the peer.
		PeerCodec: kd.CodecPolicy,
		// Whose files the friend may ask for by name.
		OthersOnly: kd.offeredOnlyElsewhere,
	}
	// Re-wire the FUSE tree here: a reconnect rebuilds KDSvc but the post-mount wiring in
	// Run() is not re-run, so without this a reconnected FUSE peer would never show
	// notify-received files. kd.FS is nil for non-FUSE and the first connect (Run backfills).
	svc.SetFS(kd.FS)

	bindings.RegisterKeibiServiceServer(grpcServer, svc)

	// Publish the server stack under kd.mu, gated on tearingDown so a reconnect finishing after
	// teardown doesn't resurrect a server on a torn-down session. serveQUICControl polls for
	// this publication to register the same impl on the QUIC server.
	kd.mu.Lock()
	if kd.tearingDown.Load() {
		kd.mu.Unlock()
		grpcServer.Stop()
		return ErrInvalidSession
	}
	kd.grpcServer = grpcServer
	kd.KDSvc = svc
	kd.mu.Unlock()

	kd.logger.Info("Starting gRPC server...")
	if err := grpcServer.Serve(ln); err != nil {
		kd.logger.Error("gRPC server exited with error", "err", err)
	}

	return nil
}

type singleConnListener struct {
	conn      net.Conn
	addr      net.Addr
	done      chan struct{}
	inUse     bool
	closeOnce sync.Once
}

func NewSingleConnListener(conn net.Conn) net.Listener {
	return &singleConnListener{
		conn: conn,
		addr: conn.LocalAddr(),
		done: make(chan struct{}),
	}
}

func (l *singleConnListener) Accept() (net.Conn, error) {
	if l.inUse {
		// Block until Close is called, then return EOF.
		<-l.done
		return nil, io.EOF
	}
	l.inUse = true
	conn := l.conn
	l.conn = nil
	return conn, nil
}

func (l *singleConnListener) Close() error {
	l.closeOnce.Do(func() {
		close(l.done)
	})
	return nil
}

func (l *singleConnListener) Addr() net.Addr {
	return l.addr
}
