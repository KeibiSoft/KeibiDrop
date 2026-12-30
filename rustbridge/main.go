// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

package main

/*
#include <stdint.h>
#ifndef _WIN32
#include <signal.h>
static void ignore_sigpipe(void) {
    signal(SIGPIPE, SIG_IGN);
}
#else
static void ignore_sigpipe(void) {}
#endif
*/
import "C"

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/KeibiSoft/KeibiDrop/pkg/codec"
	"github.com/KeibiSoft/KeibiDrop/pkg/config"
	"github.com/KeibiSoft/KeibiDrop/pkg/discovery"
	"github.com/KeibiSoft/KeibiDrop/pkg/feedback"
	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
	"github.com/KeibiSoft/KeibiDrop/pkg/logic/common"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
)

func init() {
	C.ignore_sigpipe()
}

var disc *discovery.Service
var discMu sync.Mutex

// sortedRemoteKeys returns remote file map keys in sorted order.
func sortedRemoteKeys() []string {
	keys := make([]string, 0, len(kd.SyncTracker.RemoteFiles))
	for k := range kd.SyncTracker.RemoteFiles {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// sortedLocalKeys returns local file map keys in sorted order.
func sortedLocalKeys() []string {
	keys := make([]string, 0, len(kd.SyncTracker.LocalFiles))
	for k := range kd.SyncTracker.LocalFiles {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

var kd *common.KeibiDrop

// kdCtx is the process context: the presence heartbeat, the auto-connect
// watchdog, the throughput sampler and the reachability probe run on it, and
// a later call can arm the watchdog on it. Only KD_Stop ends it, through
// kdCancel. It must never be the engine's session cancel: kd.Cancel is what
// Stop() calls on every disconnect, and while it was this cancel the first
// disconnect of a run ended all four loops (0.4.8, 2026-09-16: no heartbeat
// and no redial for the rest of the process).
var (
	kdCtx    context.Context
	kdCancel context.CancelFunc
)

// Last error string. The mutex makes access thread-safe.
var (
	lastErrorMu  sync.Mutex
	lastErrorMsg string
)

func setLastError(err error) {
	lastErrorMu.Lock()
	defer lastErrorMu.Unlock()
	if err != nil {
		lastErrorMsg = err.Error()
	} else {
		lastErrorMsg = ""
	}
}

// eventChan is a bounded queue for UI events.
var eventChan = make(chan string, 64)

//export KD_Initialize
func KD_Initialize(relayURL *C.char, inbound, outbound C.int, toMount, toSave *C.char, useFUSE C.int, prefetchOnOpen C.int, pushOnWrite C.int) C.int {
	// Load config defaults, then override with explicit parameters from Rust UI.
	// A file that cannot be parsed stops the start, as it does in kd: the defaults
	// would drop what the person set, such as incognito, and say nothing.
	cfg, err := config.Load()
	if err != nil {
		setLastError(fmt.Errorf("settings_unreadable:%w", err)) // engine_start_message words it
		return -4
	}

	r := C.GoString(relayURL)
	m := C.GoString(toMount)
	s := C.GoString(toSave)
	fuse := useFUSE != 0
	// The two collab-sync flags are tri-state: negative means use the config value.
	// 0 or 1 from older callers still wins, so the C ABI is unchanged.
	prefetch := cfg.PrefetchOnOpen
	if prefetchOnOpen >= 0 {
		prefetch = prefetchOnOpen != 0
	}
	push := cfg.PushOnWrite
	if pushOnWrite >= 0 {
		push = pushOnWrite != 0
	}

	if r == "" {
		r = cfg.Relay
	}
	if m == "" {
		m = cfg.MountPath
	}
	if s == "" {
		s = cfg.SavePath
	}
	if int(inbound) == 0 {
		inbound = C.int(cfg.InboundPort)
	}
	if int(outbound) == 0 {
		outbound = C.int(cfg.OutboundPort)
	}

	parsed, err := url.Parse(r)
	if err != nil {
		setLastError(err)
		return -1
	}

	var logWriter io.Writer = os.Stdout
	if cfg.LogFile != "" {
		if f, err := config.OpenLogFile(cfg.LogFile); err == nil {
			logWriter = f
		}
	}
	handler := slog.NewTextHandler(logWriter, &slog.HandlerOptions{Level: slog.LevelDebug})
	logger := slog.New(handler).With("component", "rustbridge")

	_ = config.EnsureDirectories(cfg)

	ctx, c := context.WithCancel(context.Background())

	instance, err := common.NewKeibiDrop(ctx, logger, fuse, parsed, int(inbound), int(outbound), m, s, prefetch, push)
	if err != nil {
		c()
		logger.Error("Failed to create KeibiDrop instance", "error", err)
		setLastError(err)
		return -2
	}
	kd = instance
	kd.Surface = "desktop" // names the desktop app's purchases
	kd.OnEvent = pushEvent
	// 0.6.0: what this app says it is, the wizard's answer and the inbox.
	kd.DeviceKind = session.KindDesktop
	kd.Usage = cfg.Usage
	kd.Inbox = cfg.InboxPath
	kd.RTCOff = !cfg.RTC
	kd.STUN = cfg.STUN
	codec.SetEnabled(cfg.Compression) // packs for friends that decode, advertises the codecs
	if err := startIdentity(kd, cfg); err != nil {
		setLastError(err)
		kd = nil
		c()
		return -3
	}
	kdCtx = ctx
	kdCancel = c
	inviteWaiter = common.NewInviteWaiter(ctx, kd, func(ans *common.InviteAnswer) {
		auto := "0"
		if ans.Auto {
			auto = "1"
		}
		pushEvent("invite_answered:" + ans.Fingerprint + ":" + ans.Name + ":" + auto)
	}, func(err error) {
		pushEvent("connect_status:" + err.Error())
	})
	kd.StartThroughputSampler(ctx)

	if len(kd.OpenInvites()) > 0 {
		// An earlier run left invites waiting (a link lives seven days):
		// keep waiting for their answers, as if this run had made them.
		startInviteAwait()
	}

	if kd.BridgeAddr == "" && cfg.BridgeAddr != "" {
		kd.BridgeAddr = cfg.BridgeAddr
	}

	// Learn reachability now, so the first connect does not pay the direct-accept stall
	// while discovering that nothing can reach this listener.
	go kd.ProbeInboundReachability(ctx)
	applySettings(cfg)
	kd.PrefetchOnOpen = prefetch // An explicit argument wins over the config.
	for _, warn := range cfg.Warnings() {
		logger.Warn("config flag note", "note", warn)
	}

	if !kd.Incognito && kd.Identity != nil && kd.AddressBook != nil && kd.AddressBook.Count() > 0 {
		go kd.StartPresenceHeartbeat(ctx)
	}

	go kd.Run()

	// The configured peer, else the one own device saved (ArmAutoConnectAtStart).
	if err := kd.ArmAutoConnectAtStart(ctx, cfg.AutoConnectPeer); err != nil {
		pushEvent("auto_connect_error:" + err.Error())
	}
	return 0
}

// startIdentity loads the identity for the app. With a saved one that cannot be
// used the engine ends and its port is free: the app says why
// (engine_start_message in main.rs), and its Retry starts this program again.
func startIdentity(engine *common.KeibiDrop, cfg config.Config) error {
	opts := common.EnableOpts{PassphraseProtect: cfg.PassphraseProtect, PassphraseProvider: readPassphraseFromStdin}
	if os.Getenv("KD_PASSPHRASE_FROM_STDIN") != "1" {
		// The Rust UI has no passphrase FFI yet: a new identity goes without one.
		opts.PassphraseProtect = false
	}
	err := engine.StartIdentity(config.ConfigDir(), cfg.Incognito, opts)
	if err == nil {
		return nil
	}
	var unusable *common.UnusableIdentityError
	if errors.As(err, &unusable) {
		err = fmt.Errorf("identity_unusable:%w", unusable.Cause)
	}
	engine.Shutdown()
	engine.Run() // returns at once and closes the listener
	return err
}

//export KD_CreateRoom
func KD_CreateRoom() C.int {
	if kd == nil {
		return -1
	}
	if err := kd.CreateRoom(); err != nil {
		setLastError(err)
		return -2
	}
	return 0
}

//export KD_JoinRoom
func KD_JoinRoom() C.int {
	if kd == nil {
		return -1
	}
	if err := kd.JoinRoom(); err != nil {
		setLastError(err)
		return -2
	}
	return 0
}

//export KD_Connect
func KD_Connect() C.int {
	if kd == nil {
		return -1
	}
	if err := kd.ConnectAndWait(); err != nil {
		setLastError(err)
		return -2
	}
	return 0
}

// KD_DecideLocalRole reports whether this peer creates (1) or joins (0) in local mode.
// CLI and mobile use the same rule, so all frontends resolve name collisions the same way.
//
//export KD_DecideLocalRole
func KD_DecideLocalRole(myName, peerName, peerAddr *C.char) C.int {
	if common.DecideLocalRole(C.GoString(myName), C.GoString(peerName), C.GoString(peerAddr)) {
		return 1
	}
	return 0
}

//export KD_AddPeerFingerprint
func KD_AddPeerFingerprint(fp *C.char) C.int {
	if kd == nil {
		return -1
	}
	// An invite is not a code (open it with KD_InviteJoin), and your own code
	// is not a peer.
	switch common.ParsePeerInput(C.GoString(fp)).Kind {
	case common.PeerInputLink, common.PeerInputTyped:
		setLastError(fmt.Errorf("this is an invite, not a code: open it with KD_InviteJoin"))
		return -2
	}
	if kd.IsOwnCode(C.GoString(fp)) {
		setLastError(common.ErrOwnCode)
		return -2
	}
	if err := kd.AddPeerFingerprint(C.GoString(fp)); err != nil {
		setLastError(err)
		return -2
	}
	return 0
}

//export KD_GetPeerFingerprint
func KD_GetPeerFingerprint() *C.char {
	if kd == nil {
		return C.CString("")
	}
	fp, _ := kd.GetPeerFingerprint()
	return C.CString(fp)
}

//export KD_AddFile
func KD_AddFile(path *C.char) C.int {
	if kd == nil {
		return -1
	}
	if err := kd.AddFile(C.GoString(path)); err != nil {
		setLastError(err)
		return -2
	}
	return 0
}

//export KD_AddFileAs
func KD_AddFileAs(localPath *C.char, remoteName *C.char) C.int {
	if kd == nil {
		return -1
	}
	if err := kd.AddFileAs(C.GoString(localPath), C.GoString(remoteName)); err != nil {
		setLastError(err)
		return -2
	}
	return 0
}

//export KD_UnshareFile
func KD_UnshareFile(name *C.char) C.int {
	if kd == nil {
		setLastError(fmt.Errorf("not initialized"))
		return -1
	}
	if err := kd.UnshareFile(C.GoString(name)); err != nil {
		setLastError(err)
		return -1
	}
	return 0
}

//export KD_ListFiles
func KD_ListFiles() *C.char {
	if kd == nil {
		return C.CString("")
	}
	remote, local := kd.ListFiles()
	out := ""
	for _, f := range remote {
		out += "remote: " + f + "\n"
	}
	for _, f := range local {
		out += "local: " + f + "\n"
	}
	return C.CString(out)
}

//export KD_PullFile
func KD_PullFile(remote, local *C.char) C.int {
	if kd == nil {
		return -1
	}
	if err := kd.PullFile(C.GoString(remote), C.GoString(local)); err != nil {
		setLastError(err)
		return -2
	}
	return 0
}

//export KD_Fingerprint
func KD_Fingerprint() *C.char {
	if kd == nil {
		return C.CString("")
	}
	fp, _ := kd.ExportFingerprint()
	return C.CString(fp)
}

// KD_InviteLink wraps a code in the invite page. It takes the code because the
// app already holds it, which also makes it work before a session exists.
//
//export KD_InviteLink
func KD_InviteLink(code *C.char) *C.char {
	return C.CString(common.InviteLink(C.GoString(code), ""))
}

//export KD_PrepareDisconnect
func KD_PrepareDisconnect() {
	if kd != nil {
		kd.StopConnectionResilience()
	}
}

//export KD_UnmountFilesystem
func KD_UnmountFilesystem() {
	if kd != nil {
		kd.StopConnectionResilience()
		_ = kd.UnmountFilesystem()
	}
}

//export KD_Disconnect
func KD_Disconnect() {
	if kd != nil {
		kd.NotifyDisconnect()
		kd.Stop()
	}
}

//export KD_Stop
func KD_Stop() {
	if kd != nil {
		// Exit runs this last, then the process ends. Wait for the unmount and the
		// listener close: a process that ends mid-unmount stays alive on macOS for
		// the 60 s macFUSE timeout, holding the port a relaunch needs (BUGS 36).
		kd.ShutdownAndWait(10 * time.Second)
	}
	if kdCancel != nil {
		kdCancel()
	}
}

//export KD_CancelDownload
func KD_CancelDownload(remoteName *C.char) C.int {
	if kd == nil {
		setLastError(fmt.Errorf("not initialized"))
		return -1
	}
	name := C.GoString(remoteName)
	if err := kd.CancelDownload(name); err != nil {
		setLastError(err)
		return -1
	}
	return 0
}

//export KD_GetDownloadProgress
func KD_GetDownloadProgress(remoteName *C.char) C.int {
	if kd == nil {
		return -1
	}
	name := C.GoString(remoteName)
	p := kd.GetDownloadProgress(name)
	if p < 0 {
		return -1
	}
	return C.int(p * 100) // 0-100 percentage
}

//export KD_PrintBanner
func KD_PrintBanner() {
	common.PrintBanner()
}

//export KD_GetFileCount
func KD_GetFileCount() C.int {
	if kd == nil {
		return 0
	}
	kd.SyncTracker.RemoteFilesMu.RLock()
	defer kd.SyncTracker.RemoteFilesMu.RUnlock()
	return C.int(len(kd.SyncTracker.RemoteFiles))
}

//export KD_GetFileName
func KD_GetFileName(index C.int) *C.char {
	if kd == nil {
		return nil
	}
	kd.SyncTracker.RemoteFilesMu.RLock()
	defer kd.SyncTracker.RemoteFilesMu.RUnlock()
	keys := sortedRemoteKeys()
	if int(index) >= len(keys) {
		return nil
	}
	return C.CString(keys[int(index)])
}

//export KD_GetLocalFileCount
func KD_GetLocalFileCount() C.int {
	if kd == nil {
		return 0
	}
	pruneLocalFilesThrottled(kd.SyncTracker)
	kd.SyncTracker.LocalFilesMu.RLock()
	defer kd.SyncTracker.LocalFilesMu.RUnlock()
	return C.int(len(kd.SyncTracker.LocalFiles))
}

//export KD_GetLocalFileName
func KD_GetLocalFileName(index C.int) *C.char {
	if kd == nil {
		return nil
	}
	kd.SyncTracker.LocalFilesMu.RLock()
	defer kd.SyncTracker.LocalFilesMu.RUnlock()
	keys := sortedLocalKeys()
	if int(index) >= len(keys) {
		return nil
	}
	return C.CString(keys[int(index)])
}

//export KD_GetFileSize
func KD_GetFileSize(index C.int) C.long {
	if kd == nil {
		return 0
	}
	kd.SyncTracker.RemoteFilesMu.RLock()
	defer kd.SyncTracker.RemoteFilesMu.RUnlock()
	keys := sortedRemoteKeys()
	if int(index) >= len(keys) {
		return 0
	}
	f, ok := kd.SyncTracker.RemoteFiles[keys[int(index)]]
	if !ok {
		return 0
	}
	return C.long(f.Size)
}

//export KD_GetFileSizeByName
func KD_GetFileSizeByName(name *C.char) C.long {
	if kd == nil {
		return 0
	}
	goName := C.GoString(name)
	kd.SyncTracker.RemoteFilesMu.RLock()
	defer kd.SyncTracker.RemoteFilesMu.RUnlock()
	// Try exact key first, then with "/" prefix
	f, ok := kd.SyncTracker.RemoteFiles[goName]
	if !ok {
		f, ok = kd.SyncTracker.RemoteFiles["/"+goName]
	}
	if !ok {
		f, ok = kd.SyncTracker.RemoteFiles[strings.TrimPrefix(goName, "/")]
	}
	if !ok {
		return 0
	}
	return C.long(f.Size)
}

//export KD_GetLocalFileRealPath
func KD_GetLocalFileRealPath(name *C.char) *C.char {
	if kd == nil {
		return nil
	}
	goName := C.GoString(name)
	kd.SyncTracker.LocalFilesMu.RLock()
	defer kd.SyncTracker.LocalFilesMu.RUnlock()
	f, ok := kd.SyncTracker.LocalFiles[goName]
	if !ok {
		return nil
	}
	return C.CString(f.RealPathOfFile)
}

//export KD_GetConnectionStatus
func KD_GetConnectionStatus() C.int {
	if kd == nil {
		return 0
	}
	if kd.HealthMonitor == nil {
		return 2 // no monitor = assume connected
	}
	switch kd.HealthMonitor.Health() {
	case session.HealthHealthy:
		return 2 // connected
	case session.HealthDegraded:
		return 3 // reconnecting
	default:
		return 0 // disconnected
	}
}

//export KD_SaveFileAt
func KD_SaveFileAt(index C.int, localPath *C.char) C.int {
	if kd == nil {
		return -1
	}
	kd.SyncTracker.RemoteFilesMu.RLock()
	keys := sortedRemoteKeys()
	kd.SyncTracker.RemoteFilesMu.RUnlock()
	if int(index) >= len(keys) {
		return -2
	}
	if err := kd.PullFile(keys[int(index)], C.GoString(localPath)); err != nil {
		setLastError(err)
		return -3
	}
	return 0
}

//export KD_SaveFileByName
func KD_SaveFileByName(name *C.char, localPath *C.char) C.int {
	if kd == nil {
		return -1
	}
	goName := C.GoString(name)
	// Try exact key, then with "/" prefix
	kd.SyncTracker.RemoteFilesMu.RLock()
	_, ok := kd.SyncTracker.RemoteFiles[goName]
	if !ok {
		if _, ok2 := kd.SyncTracker.RemoteFiles["/"+goName]; ok2 {
			goName = "/" + goName
		}
	}
	kd.SyncTracker.RemoteFilesMu.RUnlock()
	if err := kd.PullFile(goName, C.GoString(localPath)); err != nil {
		setLastError(err)
		return -3
	}
	return 0
}

//export KD_GetLastError
func KD_GetLastError() *C.char {
	lastErrorMu.Lock()
	defer lastErrorMu.Unlock()
	if lastErrorMsg == "" {
		return nil
	}
	return C.CString(lastErrorMsg)
}

//export KD_GetLastErrorAndClear
func KD_GetLastErrorAndClear() *C.char {
	lastErrorMu.Lock()
	defer lastErrorMu.Unlock()
	if lastErrorMsg == "" {
		return nil
	}
	msg := lastErrorMsg
	lastErrorMsg = ""
	return C.CString(msg)
}

//export KD_PollEvent
func KD_PollEvent() *C.char {
	select {
	case evt := <-eventChan:
		return C.CString(evt)
	default:
		return nil
	}
}

//export KD_SetupEventCallbacks
func KD_SetupEventCallbacks() {
	if kd == nil {
		return
	}

	// Wire health monitor events into the event channel.
	if kd.HealthMonitor != nil {
		origOnHealthChange := kd.HealthMonitor.OnHealthChange
		kd.HealthMonitor.OnHealthChange = func(old, new session.ConnectionHealth) {
			if origOnHealthChange != nil {
				origOnHealthChange(old, new)
			}
			pushEvent(fmt.Sprintf("health_changed:%s:%s", old.String(), new.String()))
		}
	}

	// wireReconnectEvents wires the reconnect manager events through kd.OnEvent.
}

func pushEvent(evt string) {
	select {
	case eventChan <- evt:
	default:
		// Channel full, drop oldest event.
		select {
		case <-eventChan:
		default:
		}
		eventChan <- evt
	}
}

//export KD_SetFUSEMode
func KD_SetFUSEMode(useFUSE C.int) {
	if kd != nil {
		kd.IsFUSE = useFUSE != 0
	}
}

//export KD_GetFUSEMode
func KD_GetFUSEMode() C.int {
	if kd != nil && kd.IsFUSE {
		return 1
	}
	return 0
}

//export KD_SetLocalMode
func KD_SetLocalMode(enabled C.int) {
	if kd != nil {
		kd.IsLocalMode = enabled != 0
	}
}

//export KD_GetLocalMode
func KD_GetLocalMode() C.int {
	if kd != nil && kd.IsLocalMode {
		return 1
	}
	return 0
}

// KD_GetLinkLocalAddress returns the address a friend types for a direct LAN
// connect (common.ShareableLANAddress): the private IPv4 with the port when
// there is one. The name stays for the C ABI.
//
//export KD_GetLinkLocalAddress
func KD_GetLinkLocalAddress() *C.char {
	if kd == nil {
		return C.CString("")
	}
	addr, err := common.ShareableLANAddress(kd.InboundPort())
	if err != nil {
		return C.CString("")
	}
	return C.CString(addr)
}

//export KD_SetPeerDirectAddress
func KD_SetPeerDirectAddress(addr *C.char) C.int {
	if kd == nil {
		return -1
	}
	if err := kd.SetPeerDirectAddress(C.GoString(addr)); err != nil {
		setLastError(err)
		return -2
	}
	return 0
}

//export KD_StartDiscovery
func KD_StartDiscovery() {
	discMu.Lock()
	defer discMu.Unlock()
	if disc != nil {
		return
	}
	port := 26001
	if kd != nil {
		port = kd.InboundPort()
		kd.IsLocalMode = true
	}
	disc = discovery.New(port, slog.Default())
	_ = disc.Start()
}

//export KD_StopDiscovery
func KD_StopDiscovery() {
	discMu.Lock()
	defer discMu.Unlock()
	if disc != nil {
		disc.Stop()
		disc = nil
	}
	if kd != nil {
		kd.IsLocalMode = false
	}
}

//export KD_GetDiscoveryName
func KD_GetDiscoveryName() *C.char {
	discMu.Lock()
	defer discMu.Unlock()
	if disc == nil {
		return C.CString("")
	}
	return C.CString(disc.Name())
}

//export KD_GetDiscoveredPeerCount
func KD_GetDiscoveredPeerCount() C.int {
	discMu.Lock()
	defer discMu.Unlock()
	if disc == nil {
		return 0
	}
	return C.int(len(disc.Peers()))
}

//export KD_GetDiscoveredPeerName
func KD_GetDiscoveredPeerName(i C.int) *C.char {
	discMu.Lock()
	defer discMu.Unlock()
	if disc == nil {
		return C.CString("")
	}
	peers := disc.Peers()
	if int(i) < 0 || int(i) >= len(peers) {
		return C.CString("")
	}
	return C.CString(peers[int(i)].Name)
}

//export KD_GetDiscoveredPeerAddr
func KD_GetDiscoveredPeerAddr(i C.int) *C.char {
	discMu.Lock()
	defer discMu.Unlock()
	if disc == nil {
		return C.CString("")
	}
	peers := disc.Peers()
	if int(i) < 0 || int(i) >= len(peers) {
		return C.CString("")
	}
	return C.CString(peers[int(i)].Addr)
}

//export KD_ClearDiscoveredPeers
func KD_ClearDiscoveredPeers() {
	discMu.Lock()
	defer discMu.Unlock()
	if disc != nil {
		disc.ClearPeers()
	}
}

//export KD_GetConnectionMode
func KD_GetConnectionMode() *C.char {
	if kd == nil {
		return C.CString("")
	}
	return C.CString(string(kd.ConnectionMode))
}

// KD_GetQUICLane reports the QUIC control lane as "up" or "down (<reason>)". On a bridge
// session the lane is what keeps seeks interactive, so its state must be readable.
//
//export KD_GetQUICLane
func KD_GetQUICLane() *C.char {
	if kd == nil {
		return C.CString("")
	}
	return C.CString(kd.QUICLaneStatus())
}

// KD_RTCLane is 1 while the session runs on the WebRTC lane with a browser
// friend: a direct session over data channels instead of TCP. 0 otherwise, also
// after a reconnect, which takes the bridge.
//
//export KD_RTCLane
func KD_RTCLane() C.int {
	if kd == nil || !kd.RTCLane() {
		return 0
	}
	return 1
}

//export KD_SetStrictMode
func KD_SetStrictMode(enabled C.int) {
	if kd != nil {
		kd.StrictMode = enabled != 0
	}
}

//export KD_GetVersion
func KD_GetVersion() *C.char {
	return C.CString(common.Version + " (" + common.CommitHash + ")")
}

// KD_CheckUpdate fetches the newest released version from keibidrop.com
// and returns it when this build is older. Empty string = current build,
// check disabled in config, or site unreachable. The request carries
// nothing about this install. Blocks up to 5s: call off the UI thread.
// KD_CheckUpdateJSON is the same check with the platform's answer.
//
//export KD_CheckUpdate
func KD_CheckUpdate() *C.char {
	cfg, _ := config.Load()
	if !cfg.UpdateCheck {
		return C.CString("")
	}
	info, err := config.CheckUpdate(context.Background(), common.Version)
	if err != nil || !info.Newer {
		return C.CString("")
	}
	return C.CString(info.Latest)
}

// KD_CheckUpdateJSON returns config.UpdateInfo as JSON, or "" when the check is
// off or the site did not answer. Within a day the stamp answers; force != 0
// asks now. It blocks up to 5 s: call it off the UI thread.
//
//export KD_CheckUpdateJSON
func KD_CheckUpdateJSON(force C.int) *C.char {
	cfg, _ := config.Load()
	if !cfg.UpdateCheck {
		return C.CString("")
	}
	info, err := config.CheckUpdateCached(context.Background(), common.Version, force != 0)
	if err != nil {
		return C.CString("")
	}
	b, err := json.Marshal(info)
	if err != nil {
		return C.CString("")
	}
	return C.CString(string(b))
}

// KD_SendFeedback posts a user-written report with an optional reply
// contact and a 1 to 5 star rating (0 = none). Sent: message, contact,
// rating, version, platform, surface, and with includeLogs set the newest
// 4 MiB of the app's log, sanitized. Returns 0 when sent, 1 when the
// endpoint took it without the log, -1 on failure. Blocks up to 10s, 60s
// with the log: call off the UI thread.
//
//export KD_SendFeedback
func KD_SendFeedback(message, contact *C.char, rating C.int, includeLogs C.int) C.int {
	r := feedback.Report{
		Message: C.GoString(message),
		Contact: C.GoString(contact),
		Rating:  int(rating),
		Version: common.Version,
		Surface: "desktop",
	}
	if includeLogs != 0 {
		cfg, _ := config.Load()
		logs, err := common.SanitizedLogTail(cfg.LogFile, feedback.MaxLogs)
		if err != nil {
			// The report still goes; the note says why it has no log.
			logs = common.SanitizeLogContent("log unavailable: " + err.Error())
		}
		r.Logs = logs
	}
	err := feedback.Send(r)
	if errors.Is(err, feedback.ErrSentWithoutLogs) {
		return 1
	}
	if err != nil {
		setLastError(err)
		return -1
	}
	return 0
}

//export KD_GetLogPath
func KD_GetLogPath() *C.char {
	cfg, _ := config.Load()
	return C.CString(cfg.LogFile)
}

//export KD_GetConfigPath
func KD_GetConfigPath() *C.char {
	return C.CString(config.ConfigPath())
}

//export KD_GetConfig
func KD_GetConfig() *C.char {
	cfg, _ := config.Load()
	mount := cfg.MountPath
	if kd != nil && kd.ToMount != "" {
		// The engine's mount point: on Windows the next free drive when the
		// configured one is in use.
		mount = kd.ToMount
	}
	return C.CString(configText(cfg, mount))
}

// configText is KD_GetConfig's answer, one key=value per line. share_path is
// where the peer's files show in the mount (filesystem.SharePath); the app
// shows that path and never builds it.
func configText(cfg config.Config, mount string) string {
	return fmt.Sprintf(
		"relay=%s\nsave_path=%s\nmount_path=%s\nshare_path=%s\nlog_file=%s\ninbound_port=%d\noutbound_port=%d\nbridge_addr=%s\nno_fuse=%v\nstrict_mode=%v\nscan_shared_on_start=%v\nauto_connect_peer=%s\nshare_read_only=%v\nmount_read_only=%v\npreserve_metadata=%v"+
			"\nupdate_check=%v\nprefetch_on_open=%v\nlive_collab=%v\nread_ahead_window_mb=%d\nprefetch_auto_mb=%d\nrescan_shared_seconds=%d\ncompression=%v\nlocal=%v",
		cfg.Relay, cfg.SavePath, cfg.MountPath, filesystem.SharePath(mount), cfg.LogFile,
		cfg.InboundPort, cfg.OutboundPort, cfg.BridgeAddr,
		cfg.NoFUSE, cfg.StrictMode, cfg.ScanSharedOnStart, cfg.AutoConnectPeer,
		cfg.ShareReadOnly, cfg.MountReadOnly, cfg.PreserveMetadata,
		cfg.UpdateCheck, cfg.PrefetchOnOpen, cfg.LiveCollab,
		cfg.ReadAheadWindowMB, cfg.PrefetchAutoMB, cfg.RescanSharedSeconds,
		cfg.Compression, cfg.Local,
	)
}

//export KD_GetMountBackend
func KD_GetMountBackend() *C.char {
	return C.CString(mountBackendText(filesystem.MacMountBackend()))
}

// mountBackendText is the engine's choice of a virtual folder backend, for
// the app to show and act on: "backend=fskit|fuse|" ("" = none) and
// "hint=enable-module|install-macfuse|reinstall|" ("" = nothing to do).
func mountBackendText(b filesystem.Backend, h filesystem.Hint) string {
	return "backend=" + string(b) + "\nhint=" + string(h)
}

//export KD_TokensAdd
func KD_TokensAdd(code *C.char) *C.char {
	if kd == nil {
		return C.CString("ok=0\nerr=core not started")
	}
	gb, err := kd.TokensAdd(C.GoString(code))
	if err != nil {
		return C.CString("ok=0\nerr=" + strings.ReplaceAll(err.Error(), "\n", " "))
	}
	return C.CString(fmt.Sprintf("ok=1\ngb=%.0f", gb))
}

//export KD_TokensStatus
func KD_TokensStatus() *C.char {
	if kd == nil {
		return C.CString("")
	}
	bi := kd.BridgeInfo()
	chains := 0
	for _, c := range kd.TokensSummaries() {
		if !c.Dead && c.UnitsLeft > 0 {
			chains++
		}
	}
	credit := kd.TokensCreditStatus()
	return C.CString(fmt.Sprintf(
		"wallet_gb=%.1f\nchains=%d\nvia=%s\npaid=%v\nbusy=%v\nnotice=%s\nbuy_url=%s\ncredit_level=%s\ncredit_notice=%s",
		bi.WalletGB, chains, bi.Via, bi.Paid, bi.Busy || bi.Contention,
		strings.ReplaceAll(bi.Notice, "\n", " "), common.TokensBuyURL,
		credit.Level, strings.ReplaceAll(credit.Notice, "\n", " ")))
}

// KD_TokensBuyStart returns the buy URL carrying a fresh claim ref and
// starts the background poll that adds the purchased code to the wallet
// (a tokens_added event fires when it lands).
//
//export KD_TokensBuyStart
func KD_TokensBuyStart() *C.char {
	if kd == nil {
		return C.CString("url=" + common.TokensBuyURL)
	}
	return C.CString("url=" + kd.TokensBuyStart())
}

// saveSettings changes the config file. The running engine then takes what a
// start would read: the file, and the environment over it.
func saveSettings(change func(*config.Config) error) C.int {
	if err := config.Update(change); err != nil {
		setLastError(err)
		return -1
	}
	if cfg, err := config.Load(); err == nil {
		applySettings(cfg)
	}
	return 0
}

//export KD_SaveConfig
func KD_SaveConfig(relay, savePath, mountPath *C.char) C.int {
	r, s, m := C.GoString(relay), C.GoString(savePath), C.GoString(mountPath)
	return saveSettings(func(c *config.Config) error {
		if r != "" {
			c.Relay = r
		}
		if s != "" {
			c.SavePath = s
		}
		if m != "" {
			c.MountPath = m
		}
		return nil
	})
}

// KD_SetAutoConnectPeer persists the connect-at-startup contact (name or
// fingerprint, empty clears) and applies it to the running instance. The
// watchdog arms on the next app start; an already-armed watchdog keeps its
// original target for this session.
//
//export KD_SetAutoConnectPeer
func KD_SetAutoConnectPeer(peer *C.char) C.int {
	name := C.GoString(peer)
	if rc := saveSettings(func(c *config.Config) error { c.AutoConnectPeer = name; return nil }); rc != 0 {
		return rc
	}
	if kd != nil {
		kd.AutoConnectPeer = name
	}
	return 0
}

// KD_PauseAutoConnect parks the auto-connect watchdog after the person
// cancelled its dial from the connect screen. It resumes once a session
// exists again.
//
//export KD_PauseAutoConnect
func KD_PauseAutoConnect() {
	if kd != nil {
		kd.PauseAutoConnect()
	}
}

// KD_SetNoFUSE persists the FUSE-off preference. No live mirror:
// KD_SetFUSEMode owns the running mode.
//
//export KD_SetNoFUSE
func KD_SetNoFUSE(v C.int) C.int {
	return saveSettings(func(c *config.Config) error { c.NoFUSE = v != 0; return nil })
}

// KD_SetShareReadOnly persists share_read_only and applies it to the
// running instance. The gRPC service snapshots it per connect.
//
//export KD_SetShareReadOnly
func KD_SetShareReadOnly(v C.int) C.int {
	return saveSettings(func(c *config.Config) error { c.ShareReadOnly = v != 0; return nil })
}

// KD_SetCompression persists the compression switch (on by default) and
// applies it: on packs for friends that decode and advertises the codecs; off
// sends raw and still decodes.
//
//export KD_SetCompression
func KD_SetCompression(v C.int) C.int {
	return saveSettings(func(c *config.Config) error { c.Compression = v != 0; return nil })
}

// KD_SetMountReadOnly persists mount_read_only and applies it to the
// running instance. The FUSE root reads it at the next mount.
//
//export KD_SetMountReadOnly
func KD_SetMountReadOnly(v C.int) C.int {
	return saveSettings(func(c *config.Config) error { c.MountReadOnly = v != 0; return nil })
}

// KD_SetPreserveMetadata persists preserve_metadata and applies it to
// the running instance. Files that finish saving after the change use
// the new value.
//
//export KD_SetPreserveMetadata
func KD_SetPreserveMetadata(v C.int) C.int {
	return saveSettings(func(c *config.Config) error { c.PreserveMetadata = v != 0; return nil })
}

// applySettings gives the running engine the Settings card values. It reads
// most of them at the next connection or mount.
func applySettings(cfg config.Config) {
	if kd == nil {
		return
	}
	kd.StrictMode = cfg.StrictMode
	kd.AutoCache = cfg.LiveCollab // live_collab sets macFUSE auto_cache on macOS.
	kd.PrefetchOnOpen = cfg.PrefetchOnOpen
	kd.PrefetchAutoMB = cfg.PrefetchAutoMB
	kd.ReadAheadWindowMB = cfg.ReadAheadWindowMB
	kd.ScanSharedOnStart = cfg.ScanSharedOnStart
	kd.RescanSharedSeconds = cfg.RescanSharedSeconds
	kd.ShareReadOnly = cfg.ShareReadOnly
	kd.MountReadOnly = cfg.MountReadOnly
	kd.PreserveMetadata = cfg.PreserveMetadata
	codec.SetEnabled(cfg.Compression) // packs for friends that decode, advertises the codecs
}

// KD_SetSetting saves one Settings card value and gives it to the running
// engine. config.SetTunable checks it: a refused value saves nothing, and
// the reason is the last error.
//
//export KD_SetSetting
func KD_SetSetting(key, value *C.char) C.int {
	k, v := C.GoString(key), C.GoString(value)
	return saveSettings(func(c *config.Config) error { return c.SetTunable(k, v) })
}

// KD_ResetSettings puts the Settings card values back to their defaults.
// Paths, servers, ports and the identity stay as they are.
//
//export KD_ResetSettings
func KD_ResetSettings() C.int {
	return saveSettings(func(c *config.Config) error { c.ResetTunables(); return nil })
}

//export KD_SanitizeLogs
func KD_SanitizeLogs(destPath *C.char) C.int {
	cfg, _ := config.Load()
	logPath := cfg.LogFile
	if logPath == "" {
		setLastError(fmt.Errorf("no log file configured"))
		return -1
	}
	dest := C.GoString(destPath)
	if err := common.SanitizeLogsToFile(logPath, dest); err != nil {
		setLastError(err)
		return -1
	}
	return 0
}

// readPassphraseFromStdin reads one stdin line as the passphrase when KD_PASSPHRASE_FROM_STDIN=1.
// A line reader keeps spaces; fmt.Fscan would truncate at the first whitespace.
func readPassphraseFromStdin() (string, error) {
	r := bufio.NewReader(os.Stdin)
	line, err := r.ReadString('\n')
	if err != nil && err != io.EOF {
		return "", fmt.Errorf("read passphrase from stdin: %w", err)
	}
	pp := strings.TrimRight(line, "\r\n")
	if pp == "" {
		return "", fmt.Errorf("empty passphrase from stdin")
	}
	return pp, nil
}

// ========== IDENTITY & CONTACTS ==========

//export KD_IsIncognito
func KD_IsIncognito() C.int {
	if kd == nil || kd.Incognito {
		return 1
	}
	return 0
}

//export KD_SetIncognito
func KD_SetIncognito(v C.int) *C.char {
	if kd == nil {
		return C.CString("")
	}
	newFP, err := kd.ToggleIncognito(v != 0, config.ConfigDir())
	if err != nil {
		setLastError(err)
	}
	if newFP == "" {
		ptr := KD_Fingerprint()
		return ptr
	}
	return C.CString(newFP)
}

//export KD_SetPassphraseProtect
func KD_SetPassphraseProtect(v C.int) *C.char {
	if saveSettings(func(c *config.Config) error { c.PassphraseProtect = v != 0; return nil }) != 0 {
		return C.CString("")
	}
	return C.CString("passphrase-protect toggled")
}

//export KD_IsPeerAlreadyContact
func KD_IsPeerAlreadyContact() C.int {
	if kd == nil || kd.AddressBook == nil {
		return 0
	}
	fp, err := kd.GetPeerFingerprint()
	if err != nil || fp == "" || fp == "TOFU" {
		return 0
	}
	if kd.AddressBook.Lookup(fp) != nil {
		return 1
	}
	return 0
}

//export KD_IsPeerPersistent
func KD_IsPeerPersistent() C.int {
	if kd == nil || !kd.IsPeerPersistent() {
		return 0
	}
	return 1
}

//export KD_GetContactCount
func KD_GetContactCount() C.int {
	if kd == nil || kd.AddressBook == nil {
		return 0
	}
	return C.int(kd.AddressBook.Count())
}

//export KD_GetContactName
func KD_GetContactName(index C.int) *C.char {
	if kd == nil || kd.AddressBook == nil {
		return C.CString("")
	}
	return C.CString(contactName(kd.AddressBook.List(), int(index)))
}

// contactName is the window's name for contacts[i]: the engine's label, never
// empty for a saved contact. The window lists contacts by these indexes, so a
// skipped contact would shift every row below it.
func contactName(contacts []identity.Contact, i int) string {
	if i < 0 || i >= len(contacts) {
		return ""
	}
	return contacts[i].Label()
}

//export KD_GetContactFingerprint
func KD_GetContactFingerprint(index C.int) *C.char {
	if kd == nil || kd.AddressBook == nil {
		return C.CString("")
	}
	contacts := kd.AddressBook.List()
	i := int(index)
	if i < 0 || i >= len(contacts) {
		return C.CString("")
	}
	return C.CString(contacts[i].Fingerprint)
}

//export KD_AddContact
func KD_AddContact(name, fingerprint *C.char) C.int {
	if kd == nil || kd.AddressBook == nil {
		setLastError(fmt.Errorf("no address book"))
		return -1
	}
	if err := kd.AddressBook.Add(C.GoString(name), C.GoString(fingerprint)); err != nil {
		setLastError(err)
		return -1
	}
	if err := kd.AddressBook.Save(); err != nil {
		setLastError(err)
		return -1
	}
	kd.ContactAdded()
	return 0
}

//export KD_RemoveContact
func KD_RemoveContact(fingerprint *C.char) C.int {
	if kd == nil || kd.AddressBook == nil {
		setLastError(fmt.Errorf("no address book"))
		return -1
	}
	if err := kd.AddressBook.Remove(C.GoString(fingerprint)); err != nil {
		setLastError(err)
		return -1
	}
	if err := kd.AddressBook.Save(); err != nil {
		setLastError(err)
		return -1
	}
	return 0
}

//export KD_ConnectToContact
func KD_ConnectToContact(fingerprint *C.char) C.int {
	if kd == nil {
		setLastError(fmt.Errorf("not initialized"))
		return -1
	}
	if err := kd.ConnectToContact(C.GoString(fingerprint)); err != nil {
		setLastError(err)
		return -1
	}
	return 0
}

//export KD_GetContactOnline
func KD_GetContactOnline(index C.int) C.int {
	if kd == nil || kd.AddressBook == nil {
		return 0
	}
	contacts := kd.AddressBook.List()
	i := int(index)
	if i < 0 || i >= len(contacts) {
		return 0
	}
	if kd.CheckContactPresence(contacts[i].Fingerprint) {
		return 1
	}
	return 0
}

//export KD_SaveCurrentPeerAsContact
func KD_SaveCurrentPeerAsContact(name *C.char) C.int {
	if kd == nil {
		setLastError(fmt.Errorf("not initialized"))
		return -1
	}
	n := C.GoString(name)
	if err := kd.SaveCurrentPeerAsContact(n); err != nil {
		setLastError(err)
		return -1
	}
	// Auto-connect stays off until the person switches it on in the contacts
	// panel: arming it on the first save left the app redialling a friend who
	// had disconnected on purpose. The kd CLI keeps arming it for a headless box.
	return 0
}

// KD_SessionStateJSON returns the engine's SessionState as JSON: the one line
// of truth the status line shows, shared with kd status and kdmcp.
//
// KD_SessionStateLine returns state, text, mount_ready, recv_bps, sent_bps and
// throttled separated by tabs, for a caller without a JSON parser (the desktop
// app). throttled is last, so a reader of the first five is unaffected.
//
//export KD_SessionStateLine
func KD_SessionStateLine() *C.char {
	if kd == nil {
		return C.CString("idle\tNot started\tfalse\t0\t0\tfalse")
	}
	st := kd.SessionState()
	return C.CString(fmt.Sprintf("%s\t%s\t%t\t%d\t%d\t%t", st.State, st.Text, st.MountReady, st.RecvBps, st.SentBps, st.Throttled))
}

// KD_TrayModel returns the engine's TrayModel as JSON: the lines a tray icon
// shows (status, speed, an incoming send, waiting devices), worded once for
// every surface.
//
//export KD_TrayModel
func KD_TrayModel() *C.char {
	if kd == nil {
		return C.CString(`{"status":"Not started"}`)
	}
	b, err := json.Marshal(kd.TrayModel())
	if err != nil {
		return C.CString(`{"status":""}`)
	}
	return C.CString(string(b))
}

//export KD_SessionStateJSON
func KD_SessionStateJSON() *C.char {
	if kd == nil {
		return C.CString(`{"state":"idle","state_text":"Not started"}`)
	}
	b, err := json.Marshal(kd.SessionState())
	if err != nil {
		return C.CString(`{"state":"idle","state_text":""}`)
	}
	return C.CString(string(b))
}

// ========== 0.6.0: NAMES, INVITES, TRUST, SEND, NEARBY ==========
// Every export below is additive. JSON answers are the engine's own structs;
// NULL with KD_GetLastError set means failure. Events come by KD_PollEvent.

var (
	inviteWaiter    *common.InviteWaiter // set with kd
	listenLANMu     sync.Mutex
	listenLANCancel context.CancelFunc
)

func cJSON(v any) *C.char {
	b, err := json.Marshal(v)
	if err != nil {
		setLastError(err)
		return nil
	}
	return C.CString(string(b))
}

//export KD_SetName
func KD_SetName(name *C.char) C.int {
	if kd == nil {
		setLastError(fmt.Errorf("not initialized"))
		return -1
	}
	if err := kd.SetName(C.GoString(name)); err != nil {
		setLastError(err)
		return -1
	}
	discMu.Lock()
	if disc != nil {
		disc.SetIdentity(kd.Name(), kd.Kind())
	}
	discMu.Unlock()
	return 0
}

//export KD_GetName
func KD_GetName() *C.char {
	if kd == nil {
		return C.CString("")
	}
	return C.CString(kd.Name())
}

// KD_DefaultDeviceName is what the wizard prefills: the machine's host name.
//
//export KD_DefaultDeviceName
func KD_DefaultDeviceName() *C.char {
	return C.CString(common.DefaultDeviceName())
}

//export KD_SafetyWords
func KD_SafetyWords(fp *C.char) *C.char {
	return C.CString(common.SafetyWordsString(C.GoString(fp)))
}

// KD_SetUsage stores the wizard's answer (mine, friends, work) in the config
// and sets the trust a new contact gets.
//
//export KD_SetUsage
func KD_SetUsage(usage *C.char) C.int {
	if kd == nil {
		setLastError(fmt.Errorf("not initialized"))
		return -1
	}
	if err := kd.SetUsage(C.GoString(usage)); err != nil {
		setLastError(err)
		return -1
	}
	return saveSettings(func(c *config.Config) error { c.Usage = kd.Usage; return nil })
}

//export KD_GetUsage
func KD_GetUsage() *C.char {
	if kd == nil {
		return C.CString("")
	}
	return C.CString(kd.Usage)
}

// KD_SetInbox stores the inbox folder in the config and the engine.
//
//export KD_SetInbox
func KD_SetInbox(path *C.char) C.int {
	p := strings.TrimSpace(C.GoString(path))
	if p == "" {
		p = config.DefaultInboxPath()
	}
	if rc := saveSettings(func(c *config.Config) error { c.InboxPath = p; return nil }); rc != 0 {
		return rc
	}
	if kd != nil {
		kd.Inbox = p
	}
	return 0
}

//export KD_GetInbox
func KD_GetInbox() *C.char {
	if kd == nil {
		return C.CString(config.DefaultInboxPath())
	}
	return C.CString(kd.Inbox)
}

// KD_InviteCreate makes an invite (form "link" or "code"; trust "mine",
// "friend", or "" for the default) and returns it as JSON. Answers arrive as
// invite_answered, then connect_request or connect_status.
//
//export KD_InviteCreate
func KD_InviteCreate(form, trust *C.char) *C.char {
	if kd == nil {
		setLastError(fmt.Errorf("not initialized"))
		return nil
	}
	inv, err := kd.InviteCreate(C.GoString(form), C.GoString(trust))
	if err != nil {
		setLastError(err)
		return nil
	}
	startInviteAwait()
	return cJSON(inv)
}

// startInviteAwait keeps one InviteAwait running while invites are open.
func startInviteAwait() {
	if inviteWaiter != nil {
		inviteWaiter.Start()
	}
}

// KD_InviteCancel forgets the invite with that id, or every open one when
// id is empty, and ends the wait when none is left.
//
//export KD_InviteCancel
func KD_InviteCancel(id *C.char) {
	if kd == nil {
		return
	}
	want := C.GoString(id)
	for _, open := range kd.OpenInvites() {
		if want == "" || want == open {
			kd.InviteCancel(open)
		}
	}
	if inviteWaiter != nil {
		inviteWaiter.StopIfIdle()
	}
}

// KD_InviteSetNote keeps who the open invite with that id is for. It stays on
// this device.
//
//export KD_InviteSetNote
func KD_InviteSetNote(id, note *C.char) C.int {
	if kd == nil {
		setLastError(fmt.Errorf("not initialized"))
		return -1
	}
	if err := kd.InviteSetNote(C.GoString(id), C.GoString(note)); err != nil {
		setLastError(err)
		return -1
	}
	return 0
}

// KD_OpenInvites returns the open invites this app created as JSON, the first
// to expire in front. The bridge resumes their wait at start, so the app can
// show them again.
//
//export KD_OpenInvites
func KD_OpenInvites() *C.char {
	if kd == nil {
		return C.CString("[]")
	}
	return cJSON(kd.OpenInviteList())
}

// KD_InviteJoin opens what the other person sent and returns the card as JSON
// (common.InviteOffer). Connect is KD_AcceptRequest(fingerprint).
//
//export KD_InviteJoin
func KD_InviteJoin(secret *C.char) *C.char {
	if kd == nil {
		setLastError(fmt.Errorf("not initialized"))
		return nil
	}
	offer, err := kd.InviteJoin(C.GoString(secret))
	if err != nil {
		setLastError(err)
		return nil
	}
	return cJSON(offer)
}

// KD_Requests lists the requests waiting for an answer, oldest first, as
// JSON ([]common.Request).
//
//export KD_Requests
func KD_Requests() *C.char {
	if kd == nil {
		return C.CString("[]")
	}
	return cJSON(kd.Requests())
}

// KD_AcceptRequest answers yes to the request from fp (the oldest when fp is
// empty). The connect it starts runs in the background; a failure arrives
// as connect_status:<why>.
//
//export KD_AcceptRequest
func KD_AcceptRequest(fp *C.char) C.int {
	if kd == nil {
		setLastError(fmt.Errorf("not initialized"))
		return -1
	}
	want := C.GoString(fp)
	if want == "" {
		reqs := kd.Requests()
		if len(reqs) == 0 {
			setLastError(common.ErrNoSuchRequest)
			return -1
		}
		want = reqs[0].Fingerprint
	}
	if err := kd.AcceptBlocked(want); err != nil {
		setLastError(err)
		return -1
	}
	go func() {
		if err := kd.AcceptRequest(want); err != nil {
			pushEvent("connect_status:" + err.Error())
		}
	}()
	return 0
}

// KD_AcceptInvite is KD_AcceptRequest for an invite this device opened, with
// the person's answer to "this is my own device" (ownDevice 1). Without it
// the inviter is saved as a friend, whatever the invite asked for.
//
//export KD_AcceptInvite
func KD_AcceptInvite(fp *C.char, ownDevice C.int) C.int {
	if kd == nil {
		setLastError(fmt.Errorf("not initialized"))
		return -1
	}
	want := C.GoString(fp)
	if err := kd.AcceptBlocked(want); err != nil {
		setLastError(err)
		return -1
	}
	go func() {
		if err := kd.AcceptInvite(want, ownDevice == 1); err != nil {
			pushEvent("connect_status:" + err.Error())
		}
	}()
	return 0
}

//export KD_DeclineRequest
func KD_DeclineRequest(fp *C.char) C.int {
	if kd == nil {
		setLastError(fmt.Errorf("not initialized"))
		return -1
	}
	if err := kd.DeclineRequest(C.GoString(fp)); err != nil {
		setLastError(err)
		return -1
	}
	return 0
}

// Results of KD_AnswerRequest and KD_AnswerOffer: done; what the answer names
// no longer waits, so nothing was done; failed, and the last error says why.
const (
	answerDone       = 0
	answerNotWaiting = 1
	answerFailed     = -1
)

// answerRequest accepts or declines the request from fp and no other; an
// empty fp names nothing. An accept connects in the background.
func answerRequest(k *common.KeibiDrop, fp string, accept bool) (int, error) {
	waiting := false
	for _, r := range k.Requests() {
		waiting = waiting || (fp != "" && r.Fingerprint == fp)
	}
	if !waiting {
		return answerNotWaiting, common.ErrNoSuchRequest
	}
	if !accept {
		if err := k.DeclineRequest(fp); err != nil {
			return answerNotWaiting, err
		}
		return answerDone, nil
	}
	if err := k.AcceptBlocked(fp); err != nil {
		return answerFailed, err
	}
	go func() {
		// Answered elsewhere in the same moment: nothing to report.
		if err := k.AcceptRequest(fp); err != nil && !errors.Is(err, common.ErrNoSuchRequest) {
			pushEvent("connect_status:" + err.Error())
		}
	}()
	return answerDone, nil
}

// answerOffer accepts or declines the offer id and no other.
func answerOffer(k *common.KeibiDrop, id string, accept bool) (int, error) {
	var err error
	if accept {
		err = k.AcceptOfferID(id)
	} else {
		err = k.DeclineOfferID(id)
	}
	switch {
	case errors.Is(err, common.ErrOfferGone):
		return answerNotWaiting, err
	case err != nil:
		return answerFailed, err
	}
	return answerDone, nil
}

// KD_AnswerRequest accepts (accept 1) or declines the request from fp, never
// another: 0 done, 1 nothing waits from fp, -1 failed.
//
//export KD_AnswerRequest
func KD_AnswerRequest(fp *C.char, accept C.int) C.int {
	if kd == nil {
		setLastError(fmt.Errorf("not initialized"))
		return answerFailed
	}
	res, err := answerRequest(kd, C.GoString(fp), accept == 1)
	setLastError(err)
	return C.int(res)
}

// KD_AnswerOffer accepts (accept 1) or declines the offer id, never another:
// 0 done, 1 that offer no longer waits, -1 failed.
//
//export KD_AnswerOffer
func KD_AnswerOffer(id *C.char, accept C.int) C.int {
	if kd == nil {
		setLastError(fmt.Errorf("not initialized"))
		return answerFailed
	}
	res, err := answerOffer(kd, C.GoString(id), accept == 1)
	setLastError(err)
	return C.int(res)
}

// KD_SetContactTrust sets "mine" or "friend" on a saved contact. "mine" arms
// the auto-connect watchdog when nothing else is armed and stores the contact
// as auto_connect_peer.
//
//export KD_SetContactTrust
func KD_SetContactTrust(fp, level *C.char) C.int {
	if kd == nil {
		setLastError(fmt.Errorf("not initialized"))
		return -1
	}
	if err := kd.SetContactTrust(C.GoString(fp), C.GoString(level)); err != nil {
		setLastError(err)
		return -1
	}
	if kd.AutoConnectPeer == C.GoString(fp) {
		_ = saveSettings(func(c *config.Config) error {
			if c.AutoConnectPeer == "" {
				c.AutoConnectPeer = kd.AutoConnectPeer
			}
			return nil
		})
	}
	return 0
}

//export KD_SetContactAlwaysAccept
func KD_SetContactAlwaysAccept(fp *C.char, on C.int) C.int {
	if kd == nil {
		setLastError(fmt.Errorf("not initialized"))
		return -1
	}
	if err := kd.SetContactAlwaysAccept(C.GoString(fp), on != 0); err != nil {
		setLastError(err)
		return -1
	}
	return 0
}

//export KD_SetContactBlocked
func KD_SetContactBlocked(fp *C.char, on C.int) C.int {
	if kd == nil {
		setLastError(fmt.Errorf("not initialized"))
		return -1
	}
	if err := kd.SetContactBlocked(C.GoString(fp), on != 0); err != nil {
		setLastError(err)
		return -1
	}
	return 0
}

// contactInfo is the JSON KD_GetContactInfo answers, beside the index-based
// name and fingerprint getters.
type contactInfo struct {
	Name         string `json:"name"`
	Fingerprint  string `json:"fingerprint"`
	Trust        string `json:"trust"`
	Kind         string `json:"kind,omitempty"`
	TheirName    string `json:"their_name,omitempty"`
	AlwaysAccept bool   `json:"always_accept"`
	Blocked      bool   `json:"blocked"`
	SafetyWords  string `json:"safety_words"`
	Online       bool   `json:"online"`
	LastSeen     string `json:"last_seen,omitempty"`
}

// KD_GetContactInfo returns the contact at index as JSON, or NULL past the end.
//
//export KD_GetContactInfo
func KD_GetContactInfo(index C.int) *C.char {
	if kd == nil || kd.AddressBook == nil {
		return nil
	}
	contacts := kd.AddressBook.List()
	i := int(index)
	if i < 0 || i >= len(contacts) {
		return nil
	}
	c := contacts[i]
	info := contactInfo{
		Name: c.Label(), Fingerprint: c.Fingerprint, Trust: c.Trust, Kind: c.Kind, TheirName: c.TheirName,
		AlwaysAccept: c.AlwaysAccept, Blocked: c.Blocked(), SafetyWords: common.SafetyWordsString(c.Fingerprint),
		Online: kd.CheckContactPresence(c.Fingerprint),
	}
	if !c.LastSeen.IsZero() {
		info.LastSeen = c.LastSeen.Format(time.RFC3339)
	}
	return cJSON(info)
}

// KD_Send sends files to a saved contact (name or code) as one offer. paths
// is a JSON array of strings. It returns at once; send_offered:<count> or
// send_failed:<why> follows.
//
//export KD_Send
func KD_Send(contact, pathsJSON, note *C.char) C.int {
	if kd == nil {
		setLastError(fmt.Errorf("not initialized"))
		return -1
	}
	var paths []string
	if err := json.Unmarshal([]byte(C.GoString(pathsJSON)), &paths); err != nil || len(paths) == 0 {
		setLastError(fmt.Errorf("paths must be a JSON array of file paths"))
		return -1
	}
	who, n := C.GoString(contact), C.GoString(note)
	go func() {
		if err := kd.Send(who, paths, n); err != nil {
			pushEvent("send_failed:" + err.Error())
			return
		}
		pushEvent(fmt.Sprintf("send_offered:%d", len(paths)))
	}()
	return 0
}

// KD_Offer returns the offer waiting or in progress as JSON
// (common.TransferOffer), or NULL when there is none.
//
//export KD_Offer
func KD_Offer() *C.char {
	if kd == nil {
		return nil
	}
	offer := kd.Offer()
	if offer == nil {
		return nil
	}
	return cJSON(offer)
}

// KD_InboxEntries lists the files in the inbox, newest first, as JSON.
//
//export KD_InboxEntries
func KD_InboxEntries() *C.char {
	if kd == nil {
		return C.CString("[]")
	}
	entries := kd.InboxEntries()
	if entries == nil {
		entries = []string{}
	}
	return cJSON(entries)
}

// nearbyPeer is one row of KD_Nearby.
type nearbyPeer struct {
	Name        string `json:"name"`
	Addr        string `json:"addr"`
	DisplayName string `json:"display_name,omitempty"`
	Kind        string `json:"kind,omitempty"`
	Label       string `json:"label"`
}

// KD_StartNearby starts discovery for the nearby list WITHOUT switching the
// engine to local mode (KD_StartDiscovery does both; 0.6.0 shows nearby
// devices beside the internet path). Our name and kind ride the beacon.
//
//export KD_StartNearby
func KD_StartNearby() {
	discMu.Lock()
	defer discMu.Unlock()
	if disc != nil {
		return
	}
	port := 26001
	if kd != nil {
		port = kd.InboundPort()
	}
	disc = discovery.New(port, slog.Default())
	if kd != nil {
		disc.SetIdentity(kd.Name(), kd.Kind())
	}
	_ = disc.Start()
}

// KD_Nearby lists the devices discovery sees as JSON ([]nearbyPeer).
//
//export KD_Nearby
func KD_Nearby() *C.char {
	discMu.Lock()
	d := disc
	discMu.Unlock()
	out := []nearbyPeer{}
	if d != nil {
		for _, p := range d.Peers() {
			out = append(out, nearbyPeer{Name: p.Name, Addr: p.Addr, DisplayName: p.DisplayName, Kind: p.Kind, Label: p.Label()})
		}
	}
	return cJSON(out)
}

// KD_SetPeerHint tells the engine what the app knows about the device it is
// about to connect to (its nearby name and kind), so a connect_request
// names it.
//
//export KD_SetPeerHint
func KD_SetPeerHint(name, kind *C.char) {
	if kd != nil {
		kd.SetPeerHint(C.GoString(name), C.GoString(kind))
	}
}

// KD_ListenLAN waits in the background for a nearby device to tap this one. It
// ends with KD_StopListenLAN, a session, or another connect.
//
//export KD_ListenLAN
func KD_ListenLAN() C.int {
	if kd == nil {
		setLastError(fmt.Errorf("not initialized"))
		return -1
	}
	listenLANMu.Lock()
	defer listenLANMu.Unlock()
	if listenLANCancel != nil {
		return 0
	}
	ctx, cancel := context.WithCancel(kdCtx)
	listenLANCancel = cancel
	go func() {
		err := kd.ListenLAN(ctx)
		listenLANMu.Lock()
		listenLANCancel = nil
		listenLANMu.Unlock()
		if err != nil && ctx.Err() == nil && !errors.Is(err, common.ErrConnectCancelled) && !errors.Is(err, common.ErrConnectInProgress) {
			pushEvent("connect_status:" + err.Error())
		}
	}()
	return 0
}

//export KD_StopListenLAN
func KD_StopListenLAN() {
	listenLANMu.Lock()
	cancel := listenLANCancel
	listenLANMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// peerInfo is the JSON KD_PeerInfo answers: what the connected (or the
// registered) peer said about itself.
type peerInfo struct {
	Fingerprint string   `json:"fingerprint"`
	Name        string   `json:"name"`
	Kind        string   `json:"kind,omitempty"`
	Version     int      `json:"version"`
	Caps        []string `json:"caps,omitempty"`
	SafetyWords string   `json:"safety_words"`
	IsContact   bool     `json:"is_contact"`
	Label       string   `json:"label,omitempty"` // its name in the contacts here
	Persistent  bool     `json:"persistent"`
}

//export KD_PeerInfo
func KD_PeerInfo() *C.char {
	if kd == nil {
		return nil
	}
	fp, _ := kd.GetPeerFingerprint()
	ver, caps, name, kind := kd.PeerProtocol()
	info := peerInfo{
		Fingerprint: fp, Name: name, Kind: kind, Version: ver, Caps: caps,
		SafetyWords: common.SafetyWordsString(fp), Persistent: kd.IsPeerPersistent(),
	}
	if kd.AddressBook != nil && fp != "" && fp != "TOFU" {
		if c := kd.AddressBook.Lookup(fp); c != nil {
			info.IsContact, info.Label = true, c.Label()
			if info.Name == "" {
				info.Name = info.Label
			}
		}
	}
	return cJSON(info)
}

func main() {}
