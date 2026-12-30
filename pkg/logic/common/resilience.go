// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

package common

import (
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/grpc/connectivity"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	synctracker "github.com/KeibiSoft/KeibiDrop/pkg/sync-tracker"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
)

// newConfiguredHealthMonitor builds a fully-wired health monitor. Initial setup and
// the post-reconnect rebuild both use it, so their configs cannot drift. RekeyEnabled
// is the constructor default. onRekeyNeeded owns the rotation decision.
func (kd *KeibiDrop) newConfiguredHealthMonitor(sess *session.Session, client bindings.KeibiServiceClient, logger *slog.Logger) *session.HealthMonitor {
	hm := session.NewHealthMonitor(sess, client, kd.logger)
	hm.OnDisconnect = kd.onDisconnect
	hm.OnRekeyNeeded = kd.onRekeyNeeded
	hm.OnClockSkew = kd.noteClockSkew
	hm.OnInboundGone = kd.onInboundGone
	hm.OtherLaneAlive = kd.quicLaneAnsweredSince
	hm.OnTCPSilent = kd.onTCPSilent
	hm.OnSilentLost = kd.onSilentFriend
	// Near-wrap rescue watches the QUIC lane too. The lane ratchets independently of the
	// TCP pair, and the rescue re-handshake re-derives the QUIC keys.
	hm.ExtraEpoch = kd.QUICWriterEpoch
	hm.OnHealthChange = func(old, cur session.ConnectionHealth) {
		logger.Info("Connection health changed", "from", old, "to", cur)
	}
	return hm
}

func (kd *KeibiDrop) InitConnectionResilience() error {
	if kd.session == nil || kd.KDClient == nil {
		return fmt.Errorf("session or gRPC client not initialized")
	}

	logger := kd.logger.With("method", "init-connection-resilience")
	kd.peerLeaving.Store(false)

	// Debug-only: KD_REKEY_BYTES/KD_REKEY_MSGS lower the rotation thresholds, so tests
	// force a rekey without moving a gigabyte. The clamp fires sooner only, never
	// disables. The env read sits behind the debug build tag. Plain builds get zeros.
	if b, m := rekeyThresholdOverrideFromEnv(); b != 0 || m != 0 {
		ab, am := session.ApplyRekeyThresholdOverride(b, m)
		logger.Warn("DEBUG rekey threshold override active (testing only)", "bytes", ab, "msgs", am)
	}

	// RekeyEnabled defaults on in NewHealthMonitor, so reconnect rebuilds cannot drop it.
	// onRekeyNeeded decides whether a proposed rotation fires.
	// A new session measures the friend's clock again; a reconnect keeps the
	// estimate.
	kd.resetClockSkew()
	kd.HealthMonitor = kd.newConfiguredHealthMonitor(kd.session, kd.KDClient, logger)

	kd.ReconnectManager = session.NewReconnectManager(kd.session, kd.logger)
	kd.ReconnectManager.CachedPeerIP = kd.peerDirectIP()
	kd.ReconnectManager.CachedPeerPort = kd.session.PeerPort
	if !kd.IsLocalMode {
		kd.ReconnectManager.RelayRefresh = func() error {
			if newIP, err := GetGlobalIPv6(); err == nil && newIP != "" && newIP != kd.LocalIPv6IP {
				logger.Info("IP changed before reconnect, updating", "old", kd.LocalIPv6IP, "new", newIP)
				kd.LocalIPv6IP = newIP
			}
			return kd.registerRoomToRelay()
		}
		kd.ReconnectManager.RelayLookup = func(fingerprint string) (string, int, error) {
			if err := kd.getRoomFromRelay(fingerprint); err != nil {
				return "", 0, err
			}
			kd.mu.Lock()
			sess := kd.session
			kd.mu.Unlock()
			if sess == nil {
				return "", 0, fmt.Errorf("session nil during relay lookup")
			}
			return kd.peerDirectIP(), sess.PeerPort, nil
		}
	}
	kd.ReconnectManager.AcceptConn = func(timeout time.Duration) (net.Conn, error) {
		// Snapshot under kd.mu: a prior bridge fallback can close and nil the listener
		// before it reopens, and this closure runs on the reconnectLoop goroutine, which
		// Stop()'s 2s join does not guarantee has exited before Run's kd.mu-guarded
		// teardown write. Accept on a nil interface panics.
		kd.mu.Lock()
		ln := kd.listener
		kd.mu.Unlock()
		if ln == nil {
			return nil, fmt.Errorf("accept-conn: inbound listener not open")
		}
		if dl, ok := ln.(deadlineListener); ok {
			_ = dl.SetDeadline(time.Now().Add(timeout))
			return dl.Accept()
		}
		return ln.Accept()
	}
	// Order reconnect transports from the shape the session was made with and the
	// reachability hints. A direct retry against a blocked inbound only burns its
	// timeout. The made shape, not the live mode: a session that fell back to the
	// bridge in one outage retries its shape in the next.
	kd.connectMode = kd.ConnectionMode
	if kd.rtcLane.Load() {
		// The lane has no address to redial and no leg to accept on; a
		// reconnect of a WebRTC session takes the bridge, and the next connect
		// offers again.
		kd.connectMode = ModeBridge
	}
	kd.ReconnectManager.PreferDirect = func() bool {
		if kd.connectMode == ModeBridge {
			return false
		}
		return !kd.InboundBlocked() && !kd.PeerInboundBlocked()
	}
	kd.ReconnectManager.MixedLegs = func() bool {
		return kd.connectMode == ModeDirectOut || kd.connectMode == ModeDirectIn
	}
	if kd.BridgeAddr != "" {
		kd.ReconnectManager.BridgeAddr = kd.effectiveBridgeAddr()
		kd.ReconnectManager.DialBridge = func(direction string) (net.Conn, error) {
			return kd.dialBridgeDir(direction, kd.logger)
		}
	}
	kd.ReconnectManager.OnReconnected = kd.onReconnected

	kd.wireReconnectEvents()

	kd.HealthMonitor.Start()

	// Local mode has no relay, so skip the relay keepalive.
	if !kd.IsLocalMode {
		kd.RelayKeepalive = NewRelayKeepalive(kd, kd.logger)
		kd.RelayKeepalive.Start()
	}
	kd.startNetWatch()

	// Restore shared files when the same peer reconnects.
	if kd.lastSharedFiles != nil && kd.lastSharedPeerFP != "" &&
		kd.session.PeerFingerprint() == kd.lastSharedPeerFP {
		kd.SyncTracker.LocalFilesMu.Lock()
		for k, v := range kd.lastSharedFiles {
			kd.SyncTracker.LocalFiles[k] = v
		}
		kd.SyncTracker.LocalFilesMu.Unlock()
		logger.Info("Restored shared files for same peer (memory)", "count", len(kd.lastSharedFiles))
		go kd.notifyRestoredFiles(logger)
	} else if kd.sharedStore != nil && kd.dlRegistry != nil {
		tag := kd.dlRegistry.peerTag(kd.session.PeerFingerprint(), kd.registryKey)
		entries := kd.sharedStore.Load()
		var restored int
		kd.SyncTracker.LocalFilesMu.Lock()
		for _, e := range entries {
			if e.PeerTag != tag {
				continue
			}
			cleanPath := filepath.Clean(e.Path)
			info, err := os.Stat(cleanPath)
			if err != nil {
				continue
			}
			name := filepath.Base(cleanPath)
			rel := e.Rel
			if rel == "" {
				rel = name // entry from an older build: flat announce
			}
			// Keep the stored announce watermark: it becomes the re-announce
			// base. The disk mtime here would erase offline conflicts.
			kd.SyncTracker.LocalFiles[rel] = &synctracker.File{
				Name:           name,
				RelativePath:   rel,
				RealPathOfFile: cleanPath,
				Size:           uint64(info.Size()),
				LastEditTime:   e.ModTime,
			}
			restored++
		}
		kd.SyncTracker.LocalFilesMu.Unlock()
		if restored > 0 {
			logger.Info("Restored shared files for same peer (disk)", "count", restored)
			go kd.notifyRestoredFiles(logger)
		}
		if restored == 0 && len(entries) > 0 {
			kd.sharedStore.Clear()
		}
	}
	kd.lastSharedFiles = nil
	kd.lastSharedPeerFP = ""

	// Siblings live in the FUSE tree, not the tracker: a drop can strand
	// them here. Re-announce on every connect; idempotent.
	go kd.announceLocalConflictSiblings(logger)

	// Announce files already in the save folder. Runs after the restore block,
	// so restored files are already tracked and the scan skips them.
	if kd.ScanSharedOnStart {
		ctx := kd.ctx
		go func() {
			n, err := kd.ScanAndShareSaveDir(ctx)
			if err != nil {
				logger.Warn("Save folder scan stopped early", "announced", n, "error", err)
			} else if n > 0 {
				logger.Info("Announced pre-existing save folder files", "count", n)
			}
			kd.rescanSharedLoop(ctx, logger)
		}()
	}

	logger.Info("Connection resilience initialized")
	return nil
}

// StopConnectionResilience stops all resilience components. It snapshots the
// handles under kd.mu, because teardown nils the fields under the same lock and
// external callers run concurrently with it. Stop calls run outside the lock.
func (kd *KeibiDrop) StopConnectionResilience() {
	kd.mu.Lock()
	hm := kd.HealthMonitor
	rm := kd.ReconnectManager
	rk := kd.RelayKeepalive
	kd.mu.Unlock()
	if hm != nil {
		hm.Stop()
	}
	if rm != nil {
		rm.Stop()
	}
	if rk != nil {
		rk.Stop()
	}
	kd.stopNetWatch()
}

// hasActiveTransfers reports whether any download is in progress. Callers use it to
// avoid a teardown during active transfers.
func (kd *KeibiDrop) hasActiveTransfers() bool {
	kd.activeDownloadsMu.Lock()
	defer kd.activeDownloadsMu.Unlock()
	return len(kd.activeDownloads) > 0 || kd.activeFetches.Load() > 0
}

// noteFetch counts on-demand block fetches in flight for hasActiveTransfers.
// Wired into every stream provider by openStreamProvider.
func (kd *KeibiDrop) noteFetch(active bool) {
	if active {
		kd.activeFetches.Add(1)
		return
	}
	kd.activeFetches.Add(-1)
}

// rekeyCooldown bounds how often a proactive rekey may fire, so a stuck reconnect
// cannot thrash the connection.
const rekeyCooldown = 60 * time.Second

// maxDisconnectDeferrals caps how many disconnects the active-transfer guard defers.
// A transfer blocked on a dead conn never finishes, so an unbounded deferral deadlocks
// recovery. At the cap the reconnect proceeds and resumption recovers the transfer.
const maxDisconnectDeferrals = 3

// onRekeyNeeded rotates the session keys when idle and past the threshold: it drops
// the sockets, and the reconnect path re-handshakes with fresh keys. Only the
// reconnect-initiator drives it. It returns true only when it starts a rotation.
func (kd *KeibiDrop) onRekeyNeeded() bool {
	// Snapshot session and reconnect manager under kd.mu. Teardown nils them concurrently.
	kd.mu.Lock()
	sess := kd.session
	rm := kd.ReconnectManager
	kd.mu.Unlock()
	if rm == nil || sess == nil || !rm.IsReconnectInitiator() {
		return false // One initiator drives the rekey. The responder follows.
	}
	if rm.State() == session.ReconnectStateReconnecting {
		return false // A reconnect is already in flight. Do not re-enter it.
	}
	// The in-band ratchet rotates with zero pause, so re-handshake rekey is only the
	// fallback for old peers. Near the epoch-wrap guard the ratchet stops advancing,
	// and even a key-update pair must re-handshake for a fresh epoch-0 key.
	if sess.UseKeyUpdate() && !sess.NearEpochWrap() {
		return false
	}

	// Never rekey while a transfer is in flight. A socket drop would cut a trickle
	// under the idle gate mid-stream.
	if kd.hasActiveTransfers() {
		return false
	}

	// Never rekey while a REMOVE/RENAME notify is queued or in flight. The worker has no
	// retry queue, and only ADD_FILE replays, so a drop would lose the delete or rename.
	// pendingNotifies counts from dequeue, so also check the channel for a fresh entry.
	// Snapshot the channel under kd.mu: setupFilesystem replaces it on reconnect.
	kd.mu.Lock()
	notifyCh := kd.notifyCh
	kd.mu.Unlock()
	if len(notifyCh) > 0 || kd.pendingNotifies.Load() > 0 {
		return false
	}

	sess.RekeyMu.Lock()
	if !sess.LastRekeyAt.IsZero() && time.Since(sess.LastRekeyAt) < rekeyCooldown {
		sess.RekeyMu.Unlock()
		return false
	}
	sess.LastRekeyAt = time.Now()
	sess.CurrentEpoch++
	epoch := sess.CurrentEpoch
	sess.RekeyMu.Unlock()

	kd.logger.With("event", "rekey").Info("proactive forward-secrecy rekey via re-handshake", "epoch", epoch)

	// Drop the current sockets so both peers re-handshake with fresh keys, then enter
	// the initiator reconnect role. The responder follows when its monitor sees the drop.
	if in, out := sess.BothConns(); in != nil || out != nil {
		if in != nil {
			_ = in.Close()
		}
		if out != nil {
			_ = out.Close()
		}
	}
	rm.OnDisconnect()
	return true
}

// onDisconnect runs when the health monitor loses the connection.
func (kd *KeibiDrop) onDisconnect() { kd.disconnect("health_timeout", kd.tcpTransportGone(), nil) }

// tcpTransportGone reports whether the TCP session's gRPC transport is gone.
// Its dialer hands out the socket once, so it cannot come back, and a transfer
// that still moves rides QUIC. A starved live transport stays Ready.
func (kd *KeibiDrop) tcpTransportGone() bool {
	kd.mu.Lock()
	cc := kd.grpcClientConn
	kd.mu.Unlock()
	return cc != nil && cc.GetState() != connectivity.Ready
}

// onInboundGone starts the reconnect when the friend closed this side's
// inbound leg: a leg of a crossed reconnect, or a friend that went away. A
// goodbye or this side's teardown ends the session instead.
func (kd *KeibiDrop) onInboundGone(leg *session.SecureConn) {
	if kd.tearingDown.Load() || kd.peerLeaving.Load() {
		return
	}
	kd.disconnect("inbound_closed", true, leg)
}

// onTCPSilent starts the reconnect when the TCP leg received nothing while the
// QUIC lane answered. The calls waiting on the silent leg end now, so reads and
// metadata move to the QUIC lane.
func (kd *KeibiDrop) onTCPSilent() {
	if kd.tearingDown.Load() || kd.peerLeaving.Load() {
		return
	}
	kd.mu.Lock()
	dead := kd.grpcClientConn
	kd.mu.Unlock()
	kd.disconnect("tcp_silent", true, nil)
	if dead != nil {
		_ = dead.Close()
	}
}

// onSilentFriend starts the reconnect when the friend answered no heartbeat
// and the TCP leg received nothing at all meanwhile: a friend that froze, or
// lost its network, with every socket still open. Nothing rides that leg, so
// no transfer defers the verdict, and the calls waiting on it end now: a read
// gets its error, and does not wait until the friend is back.
func (kd *KeibiDrop) onSilentFriend() {
	if kd.tearingDown.Load() || kd.peerLeaving.Load() {
		return
	}
	kd.mu.Lock()
	dead := kd.grpcClientConn
	kd.mu.Unlock()
	if kd.disconnect("health_timeout", true, nil) && dead != nil {
		_ = dead.Close()
	}
}

// onNetworkLost starts the reconnect at once when the loss is certain: this
// machine moved to another network, or the friend announced that it moved.
// The old connections are dead, so a transfer in flight is no reason to wait.
func (kd *KeibiDrop) onNetworkLost(reason string) { kd.disconnect(reason, true, nil) }

// disconnect hands the session to the reconnect manager. reason names the
// cause in the reconnecting event; certain skips the deferral for transfers.
// leg, when set, is the inbound leg the verdict is about. It reports whether
// it handed the session over: false for a verdict it ignored or deferred.
func (kd *KeibiDrop) disconnect(reason string, certain bool, leg *session.SecureConn) bool {
	logger := kd.logger.With("event", "disconnect", "reason", reason)

	// A re-fired verdict (see HealthMonitor.handleFailure) after the reconnect
	// manager took over would restart its loop: leave it alone.
	kd.mu.Lock()
	owner := kd.ReconnectManager
	kd.mu.Unlock()
	if owner != nil && owner.State() != session.ReconnectStateConnected {
		return false
	}
	// The friend closes the old legs as it reconnects: a verdict about a leg a
	// reconnect replaced is stale. Read after the state, as a reconnect swaps
	// the legs before it reports connected.
	if leg != nil && !kd.isInboundLeg(leg) {
		return false
	}
	// A WebRTC lane swap closes the bridge legs it leaves and rebuilds the
	// stack itself: a verdict during it is about legs on their way out.
	if kd.rtcSwapping() {
		return false
	}

	// Do not tear down during transfers: file data starves heartbeat RPCs, so failures
	// are normal then. A stuck transfer holds the count forever, and an unbounded
	// deferral starves the reconnect it waits on. After the cap, reconnect anyway.
	if !certain && kd.hasActiveTransfers() {
		n := kd.disconnectDeferrals.Add(1)
		if n < maxDisconnectDeferrals {
			logger.Warn("Heartbeat failed but active transfers in progress, deferring disconnect",
				"deferrals", n, "max", maxDisconnectDeferrals)
			return false
		}
		logger.Warn("Active transfers still blocked after repeated failed heartbeats; reconnecting anyway",
			"deferrals", n)
	}
	kd.disconnectDeferrals.Store(0)

	logger.Warn("Connection lost, initiating reconnection")

	// Push the event to the UI, so it reacts immediately. This is a
	// "reconnecting" event and not a "peer_disconnected" one: the reconnect
	// manager below is about to retry, and a surface that reads this as the
	// end of the session tears down the reconnect it is waiting for.
	if kd.OnEvent != nil {
		kd.OnEvent("reconnecting:" + reason)
	}

	// Snapshot the resilience handles under kd.mu. Teardown nils them. Call their
	// methods outside the lock to keep the rk.mu -> kd.mu order intact.
	kd.mu.Lock()
	rk := kd.RelayKeepalive
	rm := kd.ReconnectManager
	kd.mu.Unlock()

	if rk != nil {
		rk.Pause()
	}

	if rm != nil {
		rm.OnDisconnect()
	}
	return true
}

// isInboundLeg reports whether leg is the session's inbound leg now.
func (kd *KeibiDrop) isInboundLeg(leg *session.SecureConn) bool {
	kd.mu.Lock()
	s := kd.session
	kd.mu.Unlock()
	return s != nil && s.InboundConn() == leg
}

// onReconnected rebuilds the gRPC client and server on the fresh P2P sockets, so
// later RPCs use the new connection.
func (kd *KeibiDrop) onReconnected() {
	logger := kd.logger.With("event", "reconnected")
	// Stop when Run's teardown has begun: do not rebuild a stack it concurrently nils.
	// Teardown sets tearingDown before it joins this goroutine.
	if kd.tearingDown.Load() {
		logger.Info("Reconnect ignored: shutting down")
		return
	}
	logger.Info("Connection restored")
	// The QUIC conns of the old session leave the fold set before the new
	// session's gRPC can take a fold; a kept lane goes on with its keys.
	kd.retireQUICFoldMembers()

	// Snapshot the resilience handles and session under kd.mu. Teardown rewrites them.
	kd.mu.Lock()
	rm := kd.ReconnectManager
	sess := kd.session
	rk := kd.RelayKeepalive
	hm := kd.HealthMonitor
	kd.mu.Unlock()

	if rm != nil && sess != nil {
		rm.CachedPeerIP = kd.peerDirectIP()
		rm.CachedPeerPort = sess.PeerPort
	}
	if rm != nil {
		// Before the QUIC lane restarts below: it picks its path from the mode.
		kd.setModeAfterReconnect(rm.LastTransport())
	}

	if rk != nil {
		rk.Resume()
		_ = rk.ForceRefresh()
	}

	// Stop the old health monitor before the gRPC teardown, so it does not heartbeat
	// the dead client and trigger a spurious second reconnection.
	if hm != nil {
		hm.Stop()
	}

	// Tear down stale gRPC state. Swap the handles out under kd.mu, which pairs with
	// teardown's locked swap, and stop or close the locals outside the lock.
	kd.mu.Lock()
	oldServer := kd.grpcServer
	oldConn := kd.grpcClientConn
	kd.grpcServer = nil
	kd.grpcClientConn = nil
	kd.KDClient = nil
	kd.mu.Unlock()
	if oldServer != nil {
		oldServer.Stop()
	}
	if oldConn != nil {
		oldConn.Close()
	}

	// Rebuild gRPC server on the new inbound socket.
	go func() {
		if err := kd.startGRPCServer(); err != nil {
			logger.Error("Failed to restart gRPC server after reconnect", "err", err)
		}
	}()

	// Rebuild gRPC client on the new outbound socket.
	if err := kd.connectGRPCClientWithRetry(15 * time.Second); err != nil {
		logger.Error("Failed to reconnect gRPC client", "err", err)
		return
	}

	// Teardown may have begun during the 15s connect. A monitor on a session Run tears
	// down leaks a goroutine, so skip the restart.
	if kd.tearingDown.Load() {
		logger.Info("Reconnect finished during shutdown; skipping monitor restart")
		return
	}

	// The re-handshake derived fresh QUIC keys. A direct lane is kept: conns
	// made from now on get the new keys, and the conns in use finish their
	// work. Other lanes restart.
	kd.restartQUICAfterReconnect()

	// Restart health monitoring with the fresh client. Snapshot kd.session under kd.mu,
	// because teardown writes it, and publish the new monitor under the lock.
	kd.mu.Lock()
	sess2 := kd.session
	client := kd.KDClient
	kd.mu.Unlock()
	if client != nil && sess2 != nil {
		hmNew := kd.newConfiguredHealthMonitor(sess2, client, logger)
		kd.mu.Lock()
		kd.HealthMonitor = hmNew
		kd.mu.Unlock()
		hmNew.Start()
	}

	// Auto-resume this peer's partial downloads. The receiver initiates.
	go kd.resumePartialDownloads(logger)

	// A friend that restarted during the session came back through a fresh
	// connect and knows nothing this side sent it: send it again.
	kd.checkFriendRestart(logger, false)

	// Re-announce save folder files whose announce died with the old
	// connection. The scan skips tracked files, so this is idempotent;
	// without it a failed announce stays silent until the next session.
	if kd.ScanSharedOnStart {
		kd.mu.Lock()
		scanCtx := kd.ctx
		kd.mu.Unlock()
		go func() {
			n, err := kd.ScanAndShareSaveDir(scanCtx)
			if err != nil {
				logger.Warn("Reconnect save folder scan stopped early", "announced", n, "error", err)
			} else if n > 0 {
				logger.Info("Announced save folder files after reconnect", "count", n)
			}
			kd.rescanSharedLoop(scanCtx, logger)
		}()
	}

	// Re-fold on the fresh session key to restore forward secrecy after the reconnect.
	kd.maybeStartEagerFold()

	// A session that paired on the WebRTC lane and came back on the bridge
	// offers the lane again (rtc_leg.go).
	rtcReofferHook.Load()(kd)
}

// announceLocalConflictSiblings re-announces the siblings this peer still
// owns. A drop can strand one on this side; re-announcing is idempotent.
func (kd *KeibiDrop) announceLocalConflictSiblings(logger *slog.Logger) {
	// InitConnectionResilience starts this before setupFilesystem publishes
	// kd.FS, so the field is read under kd.mu, as publishFS writes it.
	kd.mu.Lock()
	fs := kd.FS
	client := kd.KDClient
	ctx := kd.ctx
	kd.mu.Unlock()
	if fs == nil || fs.Root() == nil || client == nil || ctx == nil {
		return
	}
	for _, s := range fs.Root().UnsyncedConflictSiblings() {
		if ctx.Err() != nil {
			return
		}
		if kd.offeredOnlyElsewhere(s[0]) {
			continue // it came out of a session with another friend
		}
		info, err := os.Stat(filepath.Clean(s[1]))
		if err != nil {
			continue
		}
		atime, btime := statTimes(info)
		_, _ = client.Notify(ctx, &bindings.NotifyRequest{
			Type:        bindings.NotifyType(types.AddFile),
			Path:        s[0],
			BaseMtimeNs: -1,
			Attr: &bindings.Attr{
				Mode:             uint32(info.Mode().Perm()) | 0100000,
				Size:             info.Size(),
				AccessTime:       atime,
				ModificationTime: uint64(info.ModTime().UnixNano()),
				ChangeTime:       uint64(info.ModTime().UnixNano()),
				BirthTime:        btime,
			},
		})
		logger.Info("Re-announced conflict sibling", "path", s[0])
	}
}

// notifyRestoredFiles sends ADD_FILE for each restored LocalFile, so the peer sees
// them. It runs only after a same-peer reconnect with confirmed files.
func (kd *KeibiDrop) notifyRestoredFiles(logger *slog.Logger) {
	// Snapshot under kd.mu. This runs as a goroutine, and teardown can nil kd.KDClient and
	// swap kd.ctx on reconnect.
	kd.mu.Lock()
	client := kd.KDClient
	ctx := kd.ctx
	kd.mu.Unlock()
	if client == nil {
		return
	}
	kd.SyncTracker.LocalFilesMu.RLock()
	// Copies, taken under the lock: the watcher moves the entries forward
	// under it while this goroutine builds the announces.
	files := make([]synctracker.File, 0, len(kd.SyncTracker.LocalFiles))
	for _, v := range kd.SyncTracker.LocalFiles {
		if v != nil {
			files = append(files, *v)
		}
	}
	kd.SyncTracker.LocalFilesMu.RUnlock()

	reqs := make([]*bindings.NotifyRequest, 0, len(files))
	stamped := make([]restoredAnnounce, 0, len(files))
	for _, file := range files {
		info, err := os.Stat(filepath.Clean(file.RealPathOfFile))
		if err != nil {
			continue
		}
		atime, btime := statTimes(info)
		// An edit made while kd was down goes out above the last announce and
		// the friend's version (shareAnnounceStamp). The disk takes a raised
		// stamp.
		a := shareAnnounceStamp(info.ModTime().UnixNano(), int64(file.LastEditTime), friendVersion(kd.SyncTracker, file.RelativePath))
		if a.raised {
			if err := settleShareStamp(file.RealPathOfFile, a.stamp); err != nil {
				logger.Debug("Could not give a shared file its announced stamp", "path", file.RelativePath, "error", err)
			}
		}
		now := file
		now.Size = uint64(info.Size())
		now.LastEditTime = uint64(a.stamp)
		stamped = append(stamped, restoredAnnounce{file: now, prev: file.LastEditTime})
		// Base = our last announce watermark, not the disk mtime: an offline
		// edit above it becomes provable and is preserved, not overwritten.
		// The friend's own version, landed here, carries its own stamp.
		reqs = append(reqs, &bindings.NotifyRequest{
			Type:        bindings.NotifyType(types.AddFile),
			Path:        file.RelativePath,
			BaseMtimeNs: a.base,
			Attr: &bindings.Attr{
				Mode:             uint32(info.Mode().Perm()) | 0100000,
				Size:             info.Size(),
				AccessTime:       atime,
				ModificationTime: uint64(a.stamp),
				ChangeTime:       uint64(a.stamp),
				BirthTime:        btime,
			},
		})
	}
	// In BatchNotify batches, as a share goes out: one Notify and one log
	// line per file took 12,789 of each for a restored folder.
	sent := 0
	for start, seq := 0, uint64(1); start < len(reqs); start, seq = start+announceBatchSize, seq+1 {
		end := min(start+announceBatchSize, len(reqs))
		_, err := kd.sendAnnounceBatch(ctx, logger, &bindings.BatchNotifyRequest{
			Notifications: reqs[start:end],
			Seq:           seq,
			Timestamp:     uint64(time.Now().UnixNano()),
		})
		if err != nil {
			kd.advanceRestoredStamps(stamped[:sent])
			logger.Warn("Re-notifying peer about restored files stopped", "sent", sent, "of", len(reqs), "error", err)
			return
		}
		sent = end
	}
	kd.advanceRestoredStamps(stamped[:sent])
	if sent > 0 {
		logger.Info("Re-notified peer about restored files", "count", sent)
	}
}

// restoredAnnounce is a restored shared file as it went out again: the entry
// with the size and stamp announced, and the watermark the announce was based
// on.
type restoredAnnounce struct {
	file synctracker.File
	prev uint64
}

// advanceRestoredStamps moves the announce watermark of re-announced files to
// their sent stamp, in the tracker and the store, and seeds the watcher. An
// entry the watcher announced since the snapshot stays as it is.
func (kd *KeibiDrop) advanceRestoredStamps(sent []restoredAnnounce) {
	if len(sent) == 0 || kd.SyncTracker == nil {
		return
	}
	var moved, seeds []*synctracker.File
	kd.SyncTracker.LocalFilesMu.Lock()
	for i := range sent {
		r := &sent[i]
		f, ok := kd.SyncTracker.LocalFiles[r.file.RelativePath]
		if !ok || f == nil || f.RealPathOfFile != r.file.RealPathOfFile || f.LastEditTime != r.prev {
			continue
		}
		seeds = append(seeds, &r.file)
		if r.file.LastEditTime == r.prev {
			continue
		}
		f.Size, f.LastEditTime = r.file.Size, r.file.LastEditTime
		moved = append(moved, &r.file)
	}
	kd.SyncTracker.LocalFilesMu.Unlock()
	kd.mu.Lock()
	sess := kd.session
	kd.mu.Unlock()
	kd.updateSharedEntries(sess, moved)
	kd.seedShareWatch(seeds...)
}

// resumePartialDownloads finds this peer's bitmaps in the registry and resumes them.
// It runs after a successful reconnect.
func (kd *KeibiDrop) resumePartialDownloads(logger *slog.Logger) {
	// Snapshot kd.session under kd.mu. This detached goroutine runs while teardown can
	// nil kd.session concurrently.
	kd.mu.Lock()
	sess := kd.session
	kd.mu.Unlock()
	if kd.dlRegistry == nil || sess == nil || kd.SyncTracker == nil {
		return
	}
	tag := kd.dlRegistry.peerTag(sess.PeerFingerprint(), kd.registryKey)
	paths := kd.dlRegistry.ForPeer(tag)
	if len(paths) == 0 {
		return
	}

	// Emit the event, so the UI shows a toast.
	if kd.OnEvent != nil {
		kd.OnEvent(fmt.Sprintf("resuming_downloads:%d", len(paths)))
	}

	for _, bitmapPath := range paths {
		localPath := strings.TrimSuffix(bitmapPath, ".kdbitmap")
		remoteName, under := partialRemoteName(filepath.Clean(kd.ToSave), localPath, string(filepath.Separator))
		if !under {
			// An inbox entry has no name this side can derive: the offer that
			// pulled it resumes it on the next accept.
			logger.Debug("Partial download outside the save folder, left to its offer", "path", localPath)
			continue
		}

		// A download the person paused stays paused until they resume it.
		if kd.dlRegistry.Paused(bitmapPath) {
			logger.Debug("Partial download paused by the person, not resumed", "path", localPath)
			continue
		}

		// Stat the partial file to get the size for the synthetic entry.
		info, statErr := os.Stat(localPath)
		if statErr != nil {
			kd.dlRegistry.Unregister(bitmapPath)
			os.Remove(bitmapPath)
			continue
		}

		// Add a synthetic RemoteFiles entry, so PullFile can find it.
		kd.SyncTracker.RemoteFilesMu.Lock()
		if _, exists := kd.SyncTracker.RemoteFiles[remoteName]; !exists {
			kd.SyncTracker.RemoteFiles[remoteName] = &synctracker.File{
				RelativePath: remoteName,
				Size:         uint64(info.Size()),
			}
		}
		kd.SyncTracker.RemoteFilesMu.Unlock()

		// Resume only a pull that is not running and is still registered. A
		// running pull owns the file, and a pull that finished has left the
		// registry before it released the file. A second pull would truncate it.
		if !kd.claimPull(localPath) {
			continue
		}
		if !kd.dlRegistry.Has(bitmapPath) {
			kd.releasePull(localPath)
			continue
		}
		logger.Info("Auto-resuming download", "remoteName", remoteName)
		err := kd.pullFile(remoteName, localPath)
		if err != nil {
			// The partial file and its sidecar stay whatever the error says. A
			// Save resumes the file; a delete also drops it from the registry.
			logger.Warn("Resume failed, the partial file and its sidecar are kept", "remoteName", remoteName, "path", localPath, "err", err)
		}
		kd.releasePull(localPath)
	}
}

// partialRemoteName turns a partial download's local path back into the peer's
// name for it, relative to the save folder with forward slashes. sep is the
// join separator. False for a path outside the save folder.
func partialRemoteName(save, local, sep string) (string, bool) {
	save = strings.TrimRight(save, sep)
	if save == "" || !strings.HasPrefix(local, save+sep) {
		return "", false
	}
	name := strings.TrimLeft(strings.TrimPrefix(local, save), sep)
	if name == "" {
		return "", false
	}
	if sep != "/" {
		name = strings.ReplaceAll(name, sep, "/")
	}
	return name, true
}

func (kd *KeibiDrop) wireReconnectEvents() {
	if kd.ReconnectManager == nil {
		return
	}

	// wrapCb chains an event emission after an existing callback.
	wrapCb := func(orig func(), event string) func() {
		return func() {
			if orig != nil {
				orig()
			}
			if kd.OnEvent != nil {
				kd.OnEvent(event)
			}
		}
	}

	kd.ReconnectManager.OnReconnecting = wrapCb(kd.ReconnectManager.OnReconnecting, "reconnecting:")
	kd.ReconnectManager.OnReconnected = wrapCb(kd.ReconnectManager.OnReconnected, "reconnected:")
	// A manager that exhausted its attempts leaves a session that is running
	// with no link. The auto-connect watchdog defers to a running session, so
	// a box whose laptop slept through the retry budget waited forever (seen
	// 2026-09-06: gave_up at 12:22, nothing until a container restart at
	// 15:58). End the session and skip the rearm grace: there is no reconnect
	// left to defer to.
	origGaveUp := kd.ReconnectManager.OnGaveUp
	kd.ReconnectManager.OnGaveUp = func() {
		if origGaveUp != nil {
			origGaveUp()
		}
		if kd.autoConnectArmed.Load() {
			kd.peerSaidGoodbye.Store(true)
			go kd.cancelContext()
		}
	}
	kd.ReconnectManager.OnGaveUp = wrapCb(kd.ReconnectManager.OnGaveUp, "gave_up:")
}

// ConnectionStatus returns the current connection health status. It snapshots the
// monitor under kd.mu, because teardown nils the field under the same lock.
func (kd *KeibiDrop) ConnectionStatus() string {
	kd.mu.Lock()
	hm := kd.HealthMonitor
	kd.mu.Unlock()
	if hm == nil {
		return "unknown"
	}
	return hm.Health().String()
}

// WriterEpoch reports the in-band ratchet generation: the max writer epoch across
// both live directions, or 0 before a monitor exists. It snapshots the monitor
// under kd.mu, because teardown nils the field under the same lock; the snapshot's
// captured conns are immutable, so the epoch read itself is race-free.
func (kd *KeibiDrop) WriterEpoch() uint16 {
	kd.mu.Lock()
	hm := kd.HealthMonitor
	kd.mu.Unlock()
	if hm == nil {
		return 0
	}
	return hm.MaxWriterEpoch()
}

// ReconnectionState returns the current reconnection state. It snapshots the
// manager under kd.mu, because teardown nils the field under the same lock.
func (kd *KeibiDrop) ReconnectionState() string {
	kd.mu.Lock()
	rm := kd.ReconnectManager
	kd.mu.Unlock()
	if rm == nil {
		return "unknown"
	}
	return rm.State().String()
}

// ReconnectionAttempts returns the number of reconnection attempts.
func (kd *KeibiDrop) ReconnectionAttempts() int {
	if kd.ReconnectManager == nil {
		return 0
	}
	return kd.ReconnectManager.Attempts()
}
