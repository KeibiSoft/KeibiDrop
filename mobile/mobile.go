// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

// ABOUTME: Package mobile exposes a gomobile-compatible API for iOS and Android clients
// ABOUTME: All types use gomobile-safe primitives; file lists use index-based snapshot access

// Package mobile provides gomobile-compatible bindings for KeibiDrop.
// All exported types and functions follow gomobile restrictions:
// no maps, no slices (except []byte), no channels, no complex types.
// File lists use index-based access (GetRemoteFileCount + GetRemoteFileName).
package mobile

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/KeibiSoft/KeibiDrop/pkg/codec"
	"github.com/KeibiSoft/KeibiDrop/pkg/config"
	"github.com/KeibiSoft/KeibiDrop/pkg/discovery"
	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"

	"github.com/KeibiSoft/KeibiDrop/pkg/logic/common"
)

// API is the main entry point for mobile apps.
// Create one instance, call Initialize, then Start in a background thread.
type API struct {
	kd               *common.KeibiDrop
	running          bool
	ctxCancel        context.CancelFunc
	presenceCancel   context.CancelFunc
	logger           *slog.Logger
	op               *opState
	opTimeoutSeconds int
	savePath         string
	configDir        string

	// Event channel for health/connection events.
	eventCh   chan string
	eventOnce sync.Once

	// File list snapshots. RefreshFileList writes them; the getters read them.
	remoteSnap  fileSnapshot
	localSnap   fileSnapshot
	contactSnap contactSnapshot

	disc *discovery.Service

	// 0.6.0: the invite wait and the LAN listen in progress.
	invites      *common.InviteWaiter
	listenCancel context.CancelFunc

	mu sync.Mutex
}

type contactSnapshot struct {
	names        []string
	fingerprints []string
	online       []bool
}

// Initialize sets up the KeibiDrop engine. Call once before Start.
// savePath is the app sandbox directory for received files. Mobile has no FUSE.
func (api *API) Initialize(logFilePath string, relayURL string, inboundPort int, outboundPort int, savePath string) error {
	var wr io.Writer = os.Stderr
	if logFilePath != "" {
		f, err := config.OpenLogFile(logFilePath)
		if err != nil {
			slog.Warn("Failed to open log file, defaulting to stderr",
				"path", logFilePath, "error", err)
		} else {
			wr = f
		}
	}

	handler := slog.NewTextHandler(wr, &slog.HandlerOptions{
		Level: slog.LevelDebug,
	})
	logger := slog.New(handler).With("component", "mobile")

	parsedURL, err := url.Parse(relayURL)
	if err != nil {
		return fmt.Errorf("invalid relay URL: %w", err)
	}

	if savePath != "" {
		if err := os.MkdirAll(savePath, 0750); err != nil {
			return fmt.Errorf("create save path: %w", err)
		}
	}

	kdctx, cancel := context.WithCancel(context.Background())
	kd, err := common.NewKeibiDrop(kdctx, logger, false, parsedURL, inboundPort, outboundPort, "", savePath, false, false)
	if err != nil {
		cancel()
		return fmt.Errorf("init failed: %w", err)
	}

	// Carrier-grade NAT blocks most direct P2P on mobile.
	// The bridge relay is the primary path, so set a default.
	kd.BridgeAddr = "bridge.keibisoft.com:26600"
	// 0.6.0: a phone, and sends land in the save folder unless SetInbox says
	// otherwise.
	kd.DeviceKind = session.KindPhone
	if savePath != "" {
		kd.Inbox = savePath
	}

	api.mu.Lock()
	api.ctxCancel = cancel
	api.kd = kd
	api.invites = common.NewInviteWaiter(kdctx, kd, func(ans *common.InviteAnswer) {
		auto := "0"
		if ans.Auto {
			auto = "1"
		}
		api.emit("invite_answered:" + ans.Fingerprint + ":" + ans.Name + ":" + auto)
	}, func(err error) {
		api.emit("connect_status:" + err.Error())
	})
	api.logger = logger
	api.running = false
	api.savePath = savePath
	api.op = newOpState()
	api.opTimeoutSeconds = 10 * 60
	api.eventCh = make(chan string, 64)
	api.mu.Unlock()

	return nil
}

// SetBridgeAddr overrides the default bridge relay address.
func (api *API) SetBridgeAddr(addr string) {
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.kd != nil {
		api.kd.BridgeAddr = addr
	}
}

// Start runs the KeibiDrop event loop. Blocks until Stop is called.
// Call this from a background thread on mobile.
func (api *API) Start() error {
	api.mu.Lock()
	if api.kd == nil {
		api.mu.Unlock()
		return fmt.Errorf("not initialized")
	}
	if api.running {
		api.mu.Unlock()
		return fmt.Errorf("already running")
	}
	api.running = true
	presenceCtx, presenceCancel := context.WithCancel(context.Background())
	api.presenceCancel = presenceCancel
	api.mu.Unlock()

	go api.kd.Run()

	if api.kd.Identity != nil {
		go api.kd.StartPresenceHeartbeat(presenceCtx)
	}

	// Block until stopped.
	for {
		time.Sleep(time.Second)
		api.mu.Lock()
		r := api.running
		api.mu.Unlock()
		if !r {
			return nil
		}
	}
}

// Stop shuts down the engine. Safe to call multiple times.
func (api *API) Stop() error {
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.kd == nil {
		return nil
	}
	if api.presenceCancel != nil {
		api.presenceCancel()
	}
	if api.ctxCancel != nil {
		api.ctxCancel()
	}
	api.running = false
	return nil
}

// Disconnect ends the current session but keeps the engine alive.
// Call CreateRoom or JoinRoom again to start a new session.
func (api *API) Disconnect() error {
	if api.kd == nil {
		return fmt.Errorf("not initialized")
	}
	api.kd.NotifyDisconnect()
	api.kd.Stop()
	return nil
}

// --- Peer exchange ---

// Fingerprint returns the local fingerprint code.
// Send it to the peer over an out-of-band channel.
func (api *API) Fingerprint() (string, error) {
	if api.kd == nil {
		return "", fmt.Errorf("not initialized")
	}
	return api.kd.ExportFingerprint()
}

// RegisterPeer registers the peer's fingerprint code.
// RegisterPeer sets the expected peer fingerprint. An invite link is not a
// code (open it with InviteJoin), and your own code is not a peer.
func (api *API) RegisterPeer(fingerprint string) error {
	if api.kd != nil {
		switch common.ParsePeerInput(fingerprint).Kind {
		case common.PeerInputLink, common.PeerInputTyped:
			return fmt.Errorf("this is an invite, not a code: open it with InviteJoin")
		}
		if api.kd.IsOwnCode(fingerprint) {
			return common.ErrOwnCode
		}
	}
	if api.kd == nil {
		return fmt.Errorf("not initialized")
	}
	return api.kd.AddPeerFingerprint(fingerprint)
}

// PeerFingerprint returns the registered peer's fingerprint, or empty string.
func (api *API) PeerFingerprint() string {
	if api.kd == nil {
		return ""
	}
	fp, _ := api.kd.GetPeerFingerprint()
	return fp
}

// --- Room operations ---

// CreateRoom creates a room and waits for the peer to join. Blocking.
func (api *API) CreateRoom() error {
	if api.kd == nil {
		return fmt.Errorf("not initialized")
	}
	return api.kd.CreateRoom()
}

// JoinRoom joins a room created by the peer. Blocking.
func (api *API) JoinRoom() error {
	if api.kd == nil {
		return fmt.Errorf("not initialized")
	}
	return api.kd.JoinRoom()
}

// CreateRoomAsync starts room creation in the background.
// Poll GetOpStatus() to check progress.
func (api *API) CreateRoomAsync() error {
	if api.kd == nil {
		return fmt.Errorf("not initialized")
	}
	if api.op == nil {
		api.op = newOpState()
	}
	status, _ := api.op.get()
	if status == OpStatusRunning {
		return fmt.Errorf("operation already in progress")
	}
	api.op.set(OpStatusRunning, "creating room")
	go func() {
		if err := api.CreateRoom(); err != nil {
			api.op.set(OpStatusFailed, err.Error())
			return
		}
		api.op.set(OpStatusSucceeded, "connected")
	}()
	return nil
}

// JoinRoomAsync starts joining a room in the background.
// Poll GetOpStatus() to check progress.
func (api *API) JoinRoomAsync() error {
	if api.kd == nil {
		return fmt.Errorf("not initialized")
	}
	if api.op == nil {
		api.op = newOpState()
	}
	status, _ := api.op.get()
	if status == OpStatusRunning {
		return fmt.Errorf("operation already in progress")
	}
	api.op.set(OpStatusRunning, "joining room")
	go func() {
		if err := api.JoinRoom(); err != nil {
			api.op.set(OpStatusFailed, err.Error())
			return
		}
		api.op.set(OpStatusSucceeded, "connected")
	}()
	return nil
}

// Connect determines the creator/joiner role automatically via
// fingerprint comparison, then creates or joins a room. Blocking.
func (api *API) Connect() error {
	if api.kd == nil {
		return fmt.Errorf("not initialized")
	}
	return api.kd.Connect()
}

// ConnectAsync starts Connect in the background.
// Poll GetOpStatus() to check progress.
func (api *API) ConnectAsync() error {
	if api.kd == nil {
		return fmt.Errorf("not initialized")
	}
	if api.op == nil {
		api.op = newOpState()
	}
	status, _ := api.op.get()
	if status == OpStatusRunning {
		return fmt.Errorf("operation already in progress")
	}
	api.op.set(OpStatusRunning, "connecting")
	go func() {
		if err := api.Connect(); err != nil {
			api.op.set(OpStatusFailed, err.Error())
			return
		}
		api.op.set(OpStatusSucceeded, "connected")
	}()
	return nil
}

// CancelOp cancels the current async operation.
func (api *API) CancelOp() error {
	if api.op == nil {
		return fmt.Errorf("no operation")
	}
	api.op.set(OpStatusFailed, "cancelled")
	return api.Disconnect()
}

// GetOpStatus returns the status of the current async operation.
func (api *API) GetOpStatus() *OpStatus {
	if api.op == nil {
		return &OpStatus{Status: OpStatusIdle}
	}
	status, msg := api.op.get()
	if status == OpStatusRunning {
		timeout := api.opTimeoutSeconds
		if timeout == 0 {
			timeout = 600
		}
		api.op.mu.Lock()
		start := api.op.startedAt
		api.op.mu.Unlock()
		if time.Since(start) > time.Duration(timeout)*time.Second {
			api.op.set(OpStatusTimeout, "timed out")
			status, msg = api.op.get()
		}
	}
	return &OpStatus{Status: status, Message: msg}
}

// --- File operations ---

// ImportFile adds a local file to share with the peer.
// localPath is a device file path, for example from a file picker.
func (api *API) ImportFile(localPath string) error {
	if api.kd == nil {
		return fmt.Errorf("not initialized")
	}
	return api.kd.AddFile(localPath)
}

// ImportFileAs adds a local file with a custom remote name. The name can keep folder paths.
func (api *API) ImportFileAs(localPath string, remoteName string) error {
	if api.kd == nil {
		return fmt.Errorf("not initialized")
	}
	return api.kd.AddFileAs(localPath, remoteName)
}

// UnshareFile removes a file from the shared list without deleting from disk.
func (api *API) UnshareFile(name string) error {
	if api.kd == nil {
		return fmt.Errorf("not initialized")
	}
	return api.kd.UnshareFile(name)
}

// ExportFile downloads a file from the peer and saves it to destPath.
// destPath is the write location on the device, usually in the app sandbox.
func (api *API) ExportFile(remoteName string, destPath string) error {
	if api.kd == nil {
		return fmt.Errorf("not initialized")
	}
	if dir := filepath.Dir(destPath); dir != "." {
		if err := os.MkdirAll(dir, 0750); err != nil {
			return fmt.Errorf("create directory: %w", err)
		}
	}
	return api.kd.PullFile(remoteName, destPath)
}

// SaveFile downloads a file from the peer into the save folder.
// If the file already exists at the correct size, it skips the download.
// Returns the local path where the file was saved.
func (api *API) SaveFile(remoteName string) (string, error) {
	if api.kd == nil {
		return "", fmt.Errorf("not initialized")
	}
	localPath := filepath.Join(api.savePath, remoteName)

	// Defense in depth: refuse a name that escapes the save folder. Ingest already
	// rejects "..", this guards any other caller into this download sink.
	if rel, relErr := filepath.Rel(api.savePath, localPath); relErr != nil ||
		rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("refusing path outside the save folder: %q", remoteName)
	}

	// Check if already downloaded at correct size.
	api.kd.SyncTracker.RemoteFilesMu.RLock()
	rf, ok := api.kd.SyncTracker.RemoteFiles[remoteName]
	var expectedSize uint64
	if ok {
		expectedSize = rf.Size
	}
	api.kd.SyncTracker.RemoteFilesMu.RUnlock()

	// A file at the announced size is saved only when this install finished
	// downloading it and nothing changed since. The size alone read a killed
	// pull's pre-allocated file of zeros as saved.
	if info, statErr := os.Stat(localPath); statErr == nil {
		if expectedSize > 0 && uint64(info.Size()) == expectedSize && api.kd.CompletedDownload(localPath) {
			return localPath, nil
		}
	}

	if err := api.ExportFile(remoteName, localPath); err != nil {
		return "", err
	}
	return localPath, nil
}

// SaveAllFiles downloads all remote files to the save folder sequentially.
// Returns the number of files successfully saved.
func (api *API) SaveAllFiles() int {
	api.mu.Lock()
	kd := api.kd
	api.mu.Unlock()
	if kd == nil || kd.SyncTracker == nil {
		return 0
	}

	kd.SyncTracker.RemoteFilesMu.RLock()
	names := make([]string, 0, len(kd.SyncTracker.RemoteFiles))
	for name := range kd.SyncTracker.RemoteFiles {
		if !isInternalFile(name) {
			names = append(names, name)
		}
	}
	kd.SyncTracker.RemoteFilesMu.RUnlock()

	saved := 0
	for _, name := range names {
		if _, err := api.SaveFile(name); err == nil {
			saved++
		}
	}
	return saved
}

// CancelDownload stops an active download. Partial data stays on disk.
// Call SaveFile or ExportFile again to resume.
func (api *API) CancelDownload(remoteName string) error {
	if api.kd == nil {
		return fmt.Errorf("not initialized")
	}
	return api.kd.CancelDownload(remoteName)
}

// GetDownloadProgress returns download progress as 0-100, or -1 if not active.
func (api *API) GetDownloadProgress(remoteName string) int {
	if api.kd == nil {
		return -1
	}
	p := api.kd.GetDownloadProgress(remoteName)
	if p < 0 {
		return -1
	}
	return int(p * 100)
}

// isInternalFile returns true for macOS/FUSE internal files that should not appear in the UI.
func isInternalFile(name string) bool {
	return strings.Contains(name, ".fuse_hidden") ||
		strings.Contains(name, ".fseventsd") ||
		strings.Contains(name, ".fseventuuid") ||
		strings.Contains(name, ".DS_Store") ||
		strings.Contains(name, ".kdbitmap") ||
		strings.Contains(name, ".Trash") ||
		strings.Contains(name, ".trash") ||
		strings.Contains(name, ".Trashes")
}

// --- File lists (index-based for gomobile compatibility) ---
//
// One snapshot per poll cycle avoids races between count/name/size calls.
// api.mu protects the snapshot.

type fileSnapshot struct {
	names []string
	sizes []int64
}

func (api *API) snapshotRemoteFiles() {
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.kd == nil || api.kd.SyncTracker == nil {
		api.remoteSnap = fileSnapshot{}
		return
	}
	api.kd.SyncTracker.RemoteFilesMu.RLock()
	snap := fileSnapshot{
		names: make([]string, 0, len(api.kd.SyncTracker.RemoteFiles)),
		sizes: make([]int64, 0, len(api.kd.SyncTracker.RemoteFiles)),
	}
	for name, f := range api.kd.SyncTracker.RemoteFiles {
		if isInternalFile(name) {
			continue
		}
		snap.names = append(snap.names, name)
		snap.sizes = append(snap.sizes, int64(f.Size))
	}
	api.kd.SyncTracker.RemoteFilesMu.RUnlock()
	// Sort for stable ordering.
	sort.Slice(snap.names, func(i, j int) bool {
		return snap.names[i] < snap.names[j]
	})
	// Re-sort sizes to match name order.
	nameToSize := make(map[string]int64, len(snap.names))
	api.kd.SyncTracker.RemoteFilesMu.RLock()
	for name, f := range api.kd.SyncTracker.RemoteFiles {
		nameToSize[name] = int64(f.Size)
	}
	api.kd.SyncTracker.RemoteFilesMu.RUnlock()
	for i, name := range snap.names {
		snap.sizes[i] = nameToSize[name]
	}
	api.remoteSnap = snap
}

func (api *API) snapshotLocalFiles() {
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.kd == nil || api.kd.SyncTracker == nil {
		api.localSnap = fileSnapshot{}
		return
	}
	api.kd.SyncTracker.PruneStaleLocalFiles()
	api.kd.SyncTracker.LocalFilesMu.RLock()
	snap := fileSnapshot{
		names: make([]string, 0, len(api.kd.SyncTracker.LocalFiles)),
	}
	for name := range api.kd.SyncTracker.LocalFiles {
		if isInternalFile(name) {
			continue
		}
		snap.names = append(snap.names, name)
	}
	api.kd.SyncTracker.LocalFilesMu.RUnlock()
	sort.Strings(snap.names)
	api.localSnap = snap
}

// RefreshFileList takes a consistent snapshot of remote and local files.
// Call this once per poll cycle, then use the count/name/size getters.
func (api *API) RefreshFileList() {
	api.snapshotRemoteFiles()
	api.snapshotLocalFiles()
}

// GetRemoteFileCount returns the number of remote files in the last snapshot.
func (api *API) GetRemoteFileCount() int {
	api.mu.Lock()
	defer api.mu.Unlock()
	return len(api.remoteSnap.names)
}

// GetRemoteFileName returns the name of the remote file at index i in the
// last snapshot.  Returns empty string if i is out of bounds.
func (api *API) GetRemoteFileName(i int) string {
	api.mu.Lock()
	defer api.mu.Unlock()
	if i < 0 || i >= len(api.remoteSnap.names) {
		return ""
	}
	return api.remoteSnap.names[i]
}

// GetRemoteFileSize returns the size in bytes of the remote file at index i
// in the last snapshot.  Returns 0 if i is out of bounds.
func (api *API) GetRemoteFileSize(i int) int64 {
	api.mu.Lock()
	defer api.mu.Unlock()
	if i < 0 || i >= len(api.remoteSnap.sizes) {
		return 0
	}
	return api.remoteSnap.sizes[i]
}

// GetLocalFileCount returns the number of local files in the last snapshot.
func (api *API) GetLocalFileCount() int {
	api.mu.Lock()
	defer api.mu.Unlock()
	return len(api.localSnap.names)
}

// GetLocalFileName returns the name of the local file at index i in the
// last snapshot.  Returns empty string if i is out of bounds.
func (api *API) GetLocalFileName(i int) string {
	api.mu.Lock()
	defer api.mu.Unlock()
	if i < 0 || i >= len(api.localSnap.names) {
		return ""
	}
	return api.localSnap.names[i]
}

// --- Connection status ---

// GetConnectionStatus returns 0=disconnected, 2=connected, 3=reconnecting.
// A reconnect in flight reads 3 even though the health monitor says
// disconnected: the app ends a session it reads as disconnected for a
// second, which killed every reconnect on the phone (a 20 s airplane-mode
// cut on the emulator, 2026-09-30) until this read the reconnect state.
func (api *API) GetConnectionStatus() int {
	if api.kd == nil {
		return 0
	}
	switch api.kd.ReconnectionState() {
	case "reconnecting", "waiting_for_peer":
		return 3
	}
	// ConnectionStatus snapshots the monitor under the daemon's lock; teardown
	// nils it under the same lock.
	switch api.kd.ConnectionStatus() {
	case "unknown":
		return 2 // no monitor = assume connected
	case session.HealthHealthy.String():
		return 2 // connected
	case session.HealthDegraded.String():
		return 3 // reconnecting
	default:
		return 0 // disconnected
	}
}

// --- Events ---

// SetupEventCallbacks wires health/reconnect events into the event queue.
// Call once after Initialize, before Start.
func (api *API) SetupEventCallbacks() {
	if api.kd == nil {
		return
	}
	api.eventOnce.Do(func() {
		api.kd.OnEvent = func(event string) {
			select {
			case api.eventCh <- event:
			default:
				select {
				case <-api.eventCh:
				default:
				}
				select {
				case api.eventCh <- event:
				default:
				}
			}
		}
	})
}

// PollEvent returns the next event string, or empty string if none.
// Non-blocking. Event format: "type:payload" (e.g. "health_changed:healthy:disconnected").
func (api *API) PollEvent() string {
	select {
	case ev := <-api.eventCh:
		return ev
	default:
		return ""
	}
}

// --- Info ---

// GetVersion returns the version string.
func (api *API) GetVersion() string {
	return common.Version + " (" + common.CommitHash + ")"
}

// GetLastError returns the last error message, or empty string.
func (api *API) GetLastError() string {
	if api.kd == nil {
		return ""
	}
	// Direct calls return errors; this reports the last async operation error.
	if api.op != nil {
		status, msg := api.op.get()
		if status == OpStatusFailed {
			return msg
		}
	}
	return ""
}

// GetSavePath returns the configured save folder path.
func (api *API) GetSavePath() string {
	return api.savePath
}

// HasResumableDownload reports whether a .kdbitmap file exists for the file.
// The bitmap marks an interrupted download that can resume.
func (api *API) HasResumableDownload(remoteName string) bool {
	localPath := filepath.Join(api.savePath, remoteName)
	_, err := os.Stat(localPath + ".kdbitmap")
	return err == nil
}

// GetLocalAddress returns the address a friend types for a local mode
// connection: the private IPv4 with the port ("192.168.1.20:26431"), else the
// link-local IPv6 with its zone.
func (api *API) GetLocalAddress() string {
	port := 26431 // default inbound port
	if api.kd != nil {
		port = api.kd.InboundPort()
	}
	addr, err := common.ShareableLANAddress(port)
	if err != nil {
		return ""
	}
	return addr
}

// SetPeerDirectAddress sets the peer address for local mode.
// It also enables local mode: no relay, TOFU handshake.
func (api *API) SetPeerDirectAddress(addr string) error {
	if api.kd == nil {
		return fmt.Errorf("not initialized")
	}
	api.kd.IsLocalMode = true
	return api.kd.SetPeerDirectAddress(addr)
}

// DecideLocalRole reports whether this device creates (true) or joins (false) in local mode.
// Desktop uses the same rule, so both sides resolve name collisions the same way.
func (api *API) DecideLocalRole(myName, peerName, peerAddr string) bool {
	return common.DecideLocalRole(myName, peerName, peerAddr)
}

// GetConnectionMode returns the current connection mode: "lan", "direct", "bridge", or "" if not connected.
func (api *API) GetConnectionMode() string {
	if api.kd == nil {
		return ""
	}
	return string(api.kd.ConnectionMode)
}

// RTCLane reports whether the session runs on the WebRTC lane. Phone builds
// carry no lane, so it is false there; it exists so every surface reads the
// same engine fact.
func (api *API) RTCLane() bool {
	if api.kd == nil {
		return false
	}
	return api.kd.RTCLane()
}

// SetStrictMode toggles strict mode, which blocks the data relay fallback.
func (api *API) SetStrictMode(enabled bool) {
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.kd != nil {
		api.kd.StrictMode = enabled
	}
}

// RelayEndpoint returns the relay URL string.
func (api *API) RelayEndpoint() string {
	if api.kd == nil {
		return ""
	}
	return api.kd.RelayEndoint.String()
}

// --- LAN Discovery ---

// StartDiscovery starts the LAN presence broadcast and peer listener.
// It also enables local mode, so connections skip the relay.
func (api *API) StartDiscovery() {
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.disc != nil {
		return
	}
	port := 26431
	if api.kd != nil {
		port = api.kd.InboundPort()
		api.kd.IsLocalMode = true
	}
	logger := api.logger
	if logger == nil {
		logger = slog.Default()
	}
	api.disc = discovery.New(port, logger)
	_ = api.disc.Start()
}

// StopDiscovery stops LAN discovery and disables local mode.
func (api *API) StopDiscovery() {
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.disc != nil {
		api.disc.Stop()
		api.disc = nil
	}
	if api.kd != nil {
		api.kd.IsLocalMode = false
	}
}

// GetDiscoveryName returns this device's random display name for LAN discovery.
func (api *API) GetDiscoveryName() string {
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.disc == nil {
		return ""
	}
	return api.disc.Name()
}

// GetDiscoveredPeerCount returns the number of discovered peers on the LAN.
func (api *API) GetDiscoveredPeerCount() int {
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.disc == nil {
		return 0
	}
	return len(api.disc.Peers())
}

// GetDiscoveredPeerName returns the name of the discovered peer at index i.
func (api *API) GetDiscoveredPeerName(i int) string {
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.disc == nil {
		return ""
	}
	peers := api.disc.Peers()
	if i < 0 || i >= len(peers) {
		return ""
	}
	return peers[i].Name
}

// GetDiscoveredPeerAddr returns the address of the discovered peer at index i.
func (api *API) GetDiscoveredPeerAddr(i int) string {
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.disc == nil {
		return ""
	}
	peers := api.disc.Peers()
	if i < 0 || i >= len(peers) {
		return ""
	}
	return peers[i].Addr
}

// --- Identity ---

// GenerateMasterKeyHex returns a random 32-byte master key as a hex string.
// Store it in the platform keychain and pass it to EnablePersistentIdentity on each launch.
func GenerateMasterKeyHex() (string, error) {
	key, err := identity.GenerateMasterKey()
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(key), nil
}

// EnablePersistentIdentity loads or creates a stable device identity.
// masterKeyHex is a 64-char hex string (32 bytes) from the platform keychain.
// Call once after Initialize, before Start.
func (api *API) EnablePersistentIdentity(configDir string, masterKeyHex string) error {
	if api.kd == nil {
		return fmt.Errorf("not initialized")
	}
	keyBytes, err := hex.DecodeString(masterKeyHex)
	if err != nil {
		return fmt.Errorf("invalid master key hex: %w", err)
	}
	if len(keyBytes) != 32 {
		return fmt.Errorf("master key must be 32 bytes, got %d", len(keyBytes))
	}
	api.mu.Lock()
	api.configDir = configDir
	api.mu.Unlock()
	if err := api.kd.EnablePersistentIdentity(configDir, common.EnableOpts{
		ExternalMaster: keyBytes,
	}); err != nil {
		return err
	}
	if len(api.kd.OpenInvites()) > 0 {
		// An earlier run left invites waiting (a link lives seven days):
		// keep waiting for their answers, as if this run had made them.
		api.startInviteAwait()
	}
	return nil
}

// ToggleIncognito switches between persistent and ephemeral identity.
// Returns the new fingerprint string.
func (api *API) ToggleIncognito(incognito bool) (string, error) {
	if api.kd == nil {
		return "", fmt.Errorf("not initialized")
	}
	api.mu.Lock()
	configDir := api.configDir
	api.mu.Unlock()
	return api.kd.ToggleIncognito(incognito, configDir)
}

// IsIncognito returns whether the engine is in incognito mode.
func (api *API) IsIncognito() bool {
	if api.kd == nil {
		return false
	}
	return api.kd.Incognito
}

// IsPeerPersistent returns whether the connected peer has a stable identity.
func (api *API) IsPeerPersistent() bool {
	if api.kd == nil {
		return false
	}
	return api.kd.IsPeerPersistent()
}

// --- Contacts (index-based snapshot, like files) ---

// RefreshContacts takes a snapshot of the address book for index-based access.
func (api *API) RefreshContacts() {
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.kd == nil || api.kd.AddressBook == nil {
		api.contactSnap = contactSnapshot{}
		return
	}
	contacts := api.kd.AddressBook.List()
	snap := contactSnapshot{
		names:        make([]string, len(contacts)),
		fingerprints: make([]string, len(contacts)),
		online:       make([]bool, len(contacts)),
	}
	for i, c := range contacts {
		snap.names[i] = c.Name
		snap.fingerprints[i] = c.Fingerprint
		snap.online[i] = api.kd.CheckContactPresence(c.Fingerprint)
	}
	api.contactSnap = snap
}

// GetContactCount returns the number of contacts in the last snapshot.
func (api *API) GetContactCount() int {
	api.mu.Lock()
	defer api.mu.Unlock()
	return len(api.contactSnap.names)
}

// GetContactName returns the name of the contact at index i.
func (api *API) GetContactName(i int) string {
	api.mu.Lock()
	defer api.mu.Unlock()
	if i < 0 || i >= len(api.contactSnap.names) {
		return ""
	}
	return api.contactSnap.names[i]
}

// GetContactFingerprint returns the fingerprint of the contact at index i.
func (api *API) GetContactFingerprint(i int) string {
	api.mu.Lock()
	defer api.mu.Unlock()
	if i < 0 || i >= len(api.contactSnap.fingerprints) {
		return ""
	}
	return api.contactSnap.fingerprints[i]
}

// IsContactOnline returns whether the contact at index i is online.
func (api *API) IsContactOnline(i int) bool {
	api.mu.Lock()
	defer api.mu.Unlock()
	if i < 0 || i >= len(api.contactSnap.online) {
		return false
	}
	return api.contactSnap.online[i]
}

// AddContact adds a new contact by name and fingerprint.
func (api *API) AddContact(name string, fingerprint string) error {
	if api.kd == nil || api.kd.AddressBook == nil {
		return fmt.Errorf("no address book loaded")
	}
	if err := api.kd.AddressBook.Add(name, fingerprint); err != nil {
		return err
	}
	if err := api.kd.AddressBook.Save(); err != nil {
		return err
	}
	api.kd.ContactAdded()
	return nil
}

// RemoveContact removes a contact by fingerprint.
func (api *API) RemoveContact(fingerprint string) error {
	if api.kd == nil || api.kd.AddressBook == nil {
		return fmt.Errorf("no address book loaded")
	}
	if err := api.kd.AddressBook.Remove(fingerprint); err != nil {
		return err
	}
	return api.kd.AddressBook.Save()
}

// ConnectToContactAsync starts connecting to a saved contact in the background.
// Poll GetOpStatus() to check progress.
func (api *API) ConnectToContactAsync(fingerprint string) error {
	if api.kd == nil {
		return fmt.Errorf("not initialized")
	}
	if api.op == nil {
		api.op = newOpState()
	}
	status, _ := api.op.get()
	if status == OpStatusRunning {
		return fmt.Errorf("operation already in progress")
	}
	api.op.set(OpStatusRunning, "connecting to contact")
	go func() {
		if err := api.kd.ConnectToContact(fingerprint); err != nil {
			api.op.set(OpStatusFailed, err.Error())
			return
		}
		api.op.set(OpStatusSucceeded, "connected")
	}()
	return nil
}

// SaveCurrentPeerAsContact saves the connected peer as a named contact.
func (api *API) SaveCurrentPeerAsContact(name string) error {
	if api.kd == nil {
		return fmt.Errorf("not initialized")
	}
	return api.kd.SaveCurrentPeerAsContact(name)
}

// IsPeerAlreadyContact returns whether the connected peer is already in the address book.
func (api *API) IsPeerAlreadyContact() bool {
	if api.kd == nil || api.kd.AddressBook == nil {
		return false
	}
	fp, err := api.kd.GetPeerFingerprint()
	if err != nil || fp == "" {
		return false
	}
	return api.kd.AddressBook.Lookup(fp) != nil
}

// FormatFileSize returns a human-readable file size string.
func FormatFileSize(bytes int64) string {
	switch {
	case bytes >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(bytes)/float64(1<<30))
	case bytes >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(bytes)/float64(1<<20))
	case bytes >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(bytes)/float64(1<<10))
	default:
		return fmt.Sprintf("%d B", bytes)
	}
}

// FileTypeFromName returns a category string for a file based on its extension.
// Returns one of: "pdf", "image", "video", "audio", "code", "archive", "text", "other".
func FileTypeFromName(name string) string {
	lower := strings.ToLower(name)
	switch {
	case strings.HasSuffix(lower, ".pdf"):
		return "pdf"
	case strings.HasSuffix(lower, ".jpg") || strings.HasSuffix(lower, ".jpeg") ||
		strings.HasSuffix(lower, ".png") || strings.HasSuffix(lower, ".gif") ||
		strings.HasSuffix(lower, ".webp") || strings.HasSuffix(lower, ".heic"):
		return "image"
	case strings.HasSuffix(lower, ".mp4") || strings.HasSuffix(lower, ".mov") ||
		strings.HasSuffix(lower, ".avi") || strings.HasSuffix(lower, ".mkv") ||
		strings.HasSuffix(lower, ".webm"):
		return "video"
	case strings.HasSuffix(lower, ".mp3") || strings.HasSuffix(lower, ".wav") ||
		strings.HasSuffix(lower, ".flac") || strings.HasSuffix(lower, ".aac") ||
		strings.HasSuffix(lower, ".m4a"):
		return "audio"
	case strings.HasSuffix(lower, ".zip") || strings.HasSuffix(lower, ".tar") ||
		strings.HasSuffix(lower, ".gz") || strings.HasSuffix(lower, ".7z") ||
		strings.HasSuffix(lower, ".rar"):
		return "archive"
	case strings.HasSuffix(lower, ".go") || strings.HasSuffix(lower, ".rs") ||
		strings.HasSuffix(lower, ".py") || strings.HasSuffix(lower, ".js") ||
		strings.HasSuffix(lower, ".ts") || strings.HasSuffix(lower, ".swift") ||
		strings.HasSuffix(lower, ".kt") || strings.HasSuffix(lower, ".java"):
		return "code"
	case strings.HasSuffix(lower, ".txt") || strings.HasSuffix(lower, ".md") ||
		strings.HasSuffix(lower, ".csv") || strings.HasSuffix(lower, ".json") ||
		strings.HasSuffix(lower, ".xml") || strings.HasSuffix(lower, ".yaml"):
		return "text"
	default:
		return "other"
	}
}

// ========== 0.6.0: NAMES, INVITES, TRUST, SEND, NEARBY ==========
// gomobile-safe forms of the engine calls: strings, ints, bools and errors,
// with lists as JSON strings. PollEvent carries the desktop's events.

// SetName stores the display name friends see next to the safety words.
func (api *API) SetName(name string) error {
	if api.kd == nil {
		return fmt.Errorf("not initialized")
	}
	if err := api.kd.SetName(name); err != nil {
		return err
	}
	api.mu.Lock()
	if api.disc != nil {
		api.disc.SetIdentity(api.kd.Name(), api.kd.Kind())
	}
	api.mu.Unlock()
	return nil
}

// GetName returns the display name, "" incognito or before one was set.
func (api *API) GetName() string {
	if api.kd == nil {
		return ""
	}
	return api.kd.Name()
}

// GetKind returns what this device says it is ("phone").
func (api *API) GetKind() string {
	if api.kd == nil {
		return ""
	}
	return api.kd.Kind()
}

// SafetyWords returns the four words of a code, space separated, or "".
func SafetyWords(code string) string {
	return common.SafetyWordsString(code)
}

// SetUsage stores the wizard's answer: mine, friends or work.
func (api *API) SetUsage(usage string) error {
	if api.kd == nil {
		return fmt.Errorf("not initialized")
	}
	return api.kd.SetUsage(usage)
}

// SetCompression turns stream compression on or off for this process; a phone
// stays off by default. On packs for friends that decode and advertises the
// codecs; off sends raw and still decodes.
func (api *API) SetCompression(on bool) {
	codec.SetEnabled(on)
}

// A phone keeps compression off until it is measured on one: no codec cap, so
// no packed frames in either direction. The app turns it on with SetCompression.
func init() { codec.SetEnabled(false) }

// SetInbox sets the folder sends land in. Empty puts the save folder back.
func (api *API) SetInbox(path string) error {
	if api.kd == nil {
		return fmt.Errorf("not initialized")
	}
	if path == "" {
		path = api.savePath
	}
	if err := os.MkdirAll(path, 0750); err != nil {
		return err
	}
	api.kd.Inbox = path
	return nil
}

// GetInbox returns the folder sends land in.
func (api *API) GetInbox() string {
	if api.kd == nil {
		return ""
	}
	return api.kd.Inbox
}

// InviteCreate makes an invite (form "link" or "code"; trust "mine", "friend"
// or "" for the default) and returns it as JSON. The answer arrives as
// invite_answered, then connect_request or connect_status.
func (api *API) InviteCreate(form, trust string) (string, error) {
	if api.kd == nil {
		return "", fmt.Errorf("not initialized")
	}
	inv, err := api.kd.InviteCreate(form, trust)
	if err != nil {
		return "", err
	}
	api.startInviteAwait()
	return toJSON(inv)
}

// startInviteAwait keeps one InviteAwait running while invites are open.
func (api *API) startInviteAwait() {
	api.mu.Lock()
	w := api.invites
	api.mu.Unlock()
	if w != nil {
		w.Start()
	}
}

// emit pushes an event the way the engine's OnEvent does.
func (api *API) emit(event string) {
	if api.kd != nil && api.kd.OnEvent != nil {
		api.kd.OnEvent(event)
	}
}

// InviteCancel forgets the invite with that id, or every open one when id is
// empty.
func (api *API) InviteCancel(id string) {
	if api.kd == nil {
		return
	}
	for _, open := range api.kd.OpenInvites() {
		if id == "" || id == open {
			api.kd.InviteCancel(open)
		}
	}
	api.mu.Lock()
	w := api.invites
	api.mu.Unlock()
	if w != nil {
		w.StopIfIdle()
	}
}

// InviteSetNote keeps who the open invite with that id is for. It stays on this
// device.
func (api *API) InviteSetNote(id, note string) error {
	if api.kd == nil {
		return fmt.Errorf("not initialized")
	}
	return api.kd.InviteSetNote(id, note)
}

// OpenInvitesJSON returns the open invites this app created, the first to
// expire in front. EnablePersistentIdentity resumes their wait after a restart.
func (api *API) OpenInvitesJSON() (string, error) {
	if api.kd == nil {
		return "[]", nil
	}
	return toJSON(api.kd.OpenInviteList())
}

// InviteJoin opens a link, a scanned QR, a typed code or a full code and
// returns the card as JSON. Connect is AcceptInviteAsync(fingerprint,
// ownDevice).
func (api *API) InviteJoin(secret string) (string, error) {
	if api.kd == nil {
		return "", fmt.Errorf("not initialized")
	}
	offer, err := api.kd.InviteJoin(secret)
	if err != nil {
		return "", err
	}
	return toJSON(offer)
}

// RequestsJSON lists the requests waiting for an answer ([]common.Request).
func (api *API) RequestsJSON() string {
	if api.kd == nil {
		return "[]"
	}
	s, _ := toJSON(api.kd.Requests())
	return s
}

// AcceptRequestAsync answers yes to the request from fp (the oldest when
// empty) and connects in the background; poll GetOpStatus.
func (api *API) AcceptRequestAsync(fp string) error {
	if api.kd == nil {
		return fmt.Errorf("not initialized")
	}
	if api.op == nil {
		api.op = newOpState()
	}
	if status, _ := api.op.get(); status == OpStatusRunning {
		return fmt.Errorf("operation already in progress")
	}
	api.op.set(OpStatusRunning, "accepting")
	go func() {
		if err := api.kd.AcceptRequest(fp); err != nil {
			api.op.set(OpStatusFailed, err.Error())
			return
		}
		api.op.set(OpStatusSucceeded, "connected")
	}()
	return nil
}

// AcceptInviteAsync is AcceptRequestAsync for an invite this device opened,
// with the person's answer to "this is my own device"; poll GetOpStatus.
func (api *API) AcceptInviteAsync(fp string, ownDevice bool) error {
	if api.kd == nil {
		return fmt.Errorf("not initialized")
	}
	if api.op == nil {
		api.op = newOpState()
	}
	if status, _ := api.op.get(); status == OpStatusRunning {
		return fmt.Errorf("operation already in progress")
	}
	api.op.set(OpStatusRunning, "accepting")
	go func() {
		if err := api.kd.AcceptInvite(fp, ownDevice); err != nil {
			api.op.set(OpStatusFailed, err.Error())
			return
		}
		api.op.set(OpStatusSucceeded, "connected")
	}()
	return nil
}

// DeclineRequest answers no to the request from fp (the oldest when empty).
func (api *API) DeclineRequest(fp string) error {
	if api.kd == nil {
		return fmt.Errorf("not initialized")
	}
	return api.kd.DeclineRequest(fp)
}

// SetContactTrust sets "mine" or "friend" on a saved contact.
func (api *API) SetContactTrust(fp, level string) error {
	if api.kd == nil {
		return fmt.Errorf("not initialized")
	}
	return api.kd.SetContactTrust(fp, level)
}

// SetContactAlwaysAccept sets whether a friend's connects and sends skip the
// prompt.
func (api *API) SetContactAlwaysAccept(fp string, on bool) error {
	if api.kd == nil {
		return fmt.Errorf("not initialized")
	}
	return api.kd.SetContactAlwaysAccept(fp, on)
}

// SetContactBlocked blocks or unblocks a contact.
func (api *API) SetContactBlocked(fp string, on bool) error {
	if api.kd == nil {
		return fmt.Errorf("not initialized")
	}
	return api.kd.SetContactBlocked(fp, on)
}

// ContactInfoJSON returns the contact at index i of the last RefreshContacts
// snapshot with its 0.6.0 fields, or "" past the end.
func (api *API) ContactInfoJSON(i int) string {
	api.mu.Lock()
	fp := ""
	if i >= 0 && i < len(api.contactSnap.fingerprints) {
		fp = api.contactSnap.fingerprints[i]
	}
	online := i >= 0 && i < len(api.contactSnap.online) && api.contactSnap.online[i]
	api.mu.Unlock()
	if fp == "" || api.kd == nil || api.kd.AddressBook == nil {
		return ""
	}
	c := api.kd.AddressBook.Lookup(fp)
	if c == nil {
		return ""
	}
	s, _ := toJSON(map[string]any{
		"name": c.Label(), "fingerprint": c.Fingerprint, "trust": c.Trust, "kind": c.Kind, "their_name": c.TheirName,
		"always_accept": c.AlwaysAccept, "blocked": c.Blocked(), "safety_words": common.SafetyWordsString(c.Fingerprint),
		"online": online,
	})
	return s
}

// SendAsync sends files (pathsJSON: a JSON array of paths) to a saved contact
// as one offer, in the background; poll GetOpStatus.
func (api *API) SendAsync(contact, pathsJSON, note string) error {
	if api.kd == nil {
		return fmt.Errorf("not initialized")
	}
	var paths []string
	if err := json.Unmarshal([]byte(pathsJSON), &paths); err != nil || len(paths) == 0 {
		return fmt.Errorf("paths must be a JSON array of file paths")
	}
	if api.op == nil {
		api.op = newOpState()
	}
	if status, _ := api.op.get(); status == OpStatusRunning {
		return fmt.Errorf("operation already in progress")
	}
	api.op.set(OpStatusRunning, "sending")
	go func() {
		if err := api.kd.Send(contact, paths, note); err != nil {
			api.op.set(OpStatusFailed, err.Error())
			api.emit("send_failed:" + err.Error())
			return
		}
		api.op.set(OpStatusSucceeded, "offered")
		api.emit(fmt.Sprintf("send_offered:%d", len(paths)))
	}()
	return nil
}

// OfferJSON returns the offer waiting or in progress (common.TransferOffer), or
// "".
func (api *API) OfferJSON() string {
	if api.kd == nil {
		return ""
	}
	offer := api.kd.Offer()
	if offer == nil {
		return ""
	}
	s, _ := toJSON(offer)
	return s
}

// AcceptOffer pulls the offer into the inbox in the background.
func (api *API) AcceptOffer() error {
	if api.kd == nil {
		return fmt.Errorf("not initialized")
	}
	return api.kd.AcceptOffer()
}

// DeclineOffer drops the offer.
func (api *API) DeclineOffer() error {
	if api.kd == nil {
		return fmt.Errorf("not initialized")
	}
	return api.kd.DeclineOffer()
}

// AcceptOfferID is AcceptOffer for the offer id only, for a button that shows
// one offer: an id that no longer waits returns common.ErrOfferGone.
func (api *API) AcceptOfferID(id string) error {
	if api.kd == nil {
		return fmt.Errorf("not initialized")
	}
	return api.kd.AcceptOfferID(id)
}

// DeclineOfferID is DeclineOffer for the offer id only.
func (api *API) DeclineOfferID(id string) error {
	if api.kd == nil {
		return fmt.Errorf("not initialized")
	}
	return api.kd.DeclineOfferID(id)
}

// StartNearby starts discovery for the nearby list without switching the
// engine to local mode (StartDiscovery does both). Our name rides the beacon.
func (api *API) StartNearby() {
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.disc != nil {
		return
	}
	port := 26431
	if api.kd != nil {
		port = api.kd.InboundPort()
	}
	logger := api.logger
	if logger == nil {
		logger = slog.Default()
	}
	api.disc = discovery.New(port, logger)
	if api.kd != nil {
		api.disc.SetIdentity(api.kd.Name(), api.kd.Kind())
	}
	_ = api.disc.Start()
}

// NearbyJSON lists the devices discovery sees: name, addr, display_name, kind,
// label.
func (api *API) NearbyJSON() string {
	api.mu.Lock()
	d := api.disc
	api.mu.Unlock()
	out := []map[string]string{}
	if d != nil {
		for _, p := range d.Peers() {
			out = append(out, map[string]string{"name": p.Name, "addr": p.Addr, "display_name": p.DisplayName, "kind": p.Kind, "label": p.Label()})
		}
	}
	s, _ := toJSON(out)
	return s
}

// SetPeerHint tells the engine the nearby name and kind of the device it is
// about to connect to, so a connect_request names it.
func (api *API) SetPeerHint(name, kind string) {
	if api.kd != nil {
		api.kd.SetPeerHint(name, kind)
	}
}

// ListenLANAsync waits in the background for a nearby device to tap this one.
func (api *API) ListenLANAsync() error {
	if api.kd == nil {
		return fmt.Errorf("not initialized")
	}
	api.mu.Lock()
	if api.listenCancel != nil {
		api.mu.Unlock()
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	api.listenCancel = cancel
	api.mu.Unlock()
	go func() {
		err := api.kd.ListenLAN(ctx)
		api.mu.Lock()
		api.listenCancel = nil
		api.mu.Unlock()
		if err != nil && ctx.Err() == nil && !errors.Is(err, common.ErrConnectCancelled) && !errors.Is(err, common.ErrConnectInProgress) {
			api.emit("connect_status:" + err.Error())
		}
	}()
	return nil
}

// StopListenLAN ends ListenLANAsync.
func (api *API) StopListenLAN() {
	api.mu.Lock()
	cancel := api.listenCancel
	api.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// PeerInfoJSON returns what the connected (or registered) peer said about
// itself: fingerprint, name, kind, version, caps, safety_words, is_contact.
func (api *API) PeerInfoJSON() string {
	if api.kd == nil {
		return ""
	}
	fp, _ := api.kd.GetPeerFingerprint()
	ver, caps, name, kind := api.kd.PeerProtocol()
	isContact := false
	if api.kd.AddressBook != nil && fp != "" && fp != "TOFU" {
		if c := api.kd.AddressBook.Lookup(fp); c != nil {
			isContact = true
			if name == "" {
				name = c.Label()
			}
		}
	}
	s, _ := toJSON(map[string]any{
		"fingerprint": fp, "name": name, "kind": kind, "version": ver, "caps": caps,
		"safety_words": common.SafetyWordsString(fp), "is_contact": isContact, "persistent": api.kd.IsPeerPersistent(),
	})
	return s
}

func toJSON(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(b), nil
}
