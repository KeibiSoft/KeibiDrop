// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

// ABOUTME: kd is a non-interactive CLI for KeibiDrop, designed for AI agents.
// ABOUTME: "kd start" runs a daemon; all other commands talk to it via Unix socket.

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/KeibiSoft/KeibiDrop/cmd/internal/checkfuse"
	"github.com/KeibiSoft/KeibiDrop/pkg/codec"
	"github.com/KeibiSoft/KeibiDrop/pkg/config"
	"github.com/KeibiSoft/KeibiDrop/pkg/discovery"
	"github.com/KeibiSoft/KeibiDrop/pkg/feedback"
	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
	"github.com/KeibiSoft/KeibiDrop/pkg/logic/common"
	"golang.org/x/term"
)

var eventCh = make(chan string, 64)

// Local mode discovery state. The names give a deterministic role tiebreak.
var (
	localMyName       string
	localPeerName     string
	discoveredPeerMap map[string]string // addr → name
	daemonDisc        *discovery.Service
)

// discMu guards localMyName, localPeerName, discoveredPeerMap, daemonDisc. Every kd command
// runs dispatch in its own goroutine (see runDaemon's accept loop), so these package globals
// are concurrently accessed. Hold discMu only around the variable touches themselves, never
// across a sleep or a discovery.Service call that can block: see cmdDiscover.
var discMu sync.Mutex

// shutdownWait bounds how long stop and SIGTERM wait for the engine's teardown.
// The FUSE unmount alone may take 3 s, then a forced unmount.
const shutdownWait = 10 * time.Second

// --- JSON protocol ---

type Request struct {
	Command string   `json:"command"`
	Args    []string `json:"args,omitempty"`
	// TimeoutS caps a blocking verb. Zero means the verb's own default.
	TimeoutS int `json:"timeout_s,omitempty"`
}

type Response struct {
	OK    bool            `json:"ok"`
	Data  json.RawMessage `json:"data,omitempty"`
	Error string          `json:"error,omitempty"`
	// Code is a stable machine-readable classification of Error, added for
	// agents. Empty on success. See the code* constants in agent.go.
	Code string `json:"code,omitempty"`
}

func okResponse(data any) Response {
	b, _ := json.Marshal(data)
	return Response{OK: true, Data: b}
}

// errResponse keeps the Error text every existing caller already produces and
// classifies it into a stable Code, so agents branch on the code and humans
// still read the message.
func errResponse(msg string) Response {
	return Response{OK: false, Error: msg, Code: classifyMessage(msg)}
}

// promptPassphraseFromTTY reads a passphrase from the terminal without echo.
// It uses os.Stdin.Fd(), not syscall.Stdin, because syscall.Stdin is a Handle on Windows.
func promptPassphraseFromTTY() (string, error) {
	fmt.Fprint(os.Stderr, "Passphrase: ")
	pw, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", err
	}
	return string(pw), nil
}

// --- Daemon ---

func runDaemon() {
	sock, err := socketPath()
	if err != nil {
		fmt.Fprintf(os.Stderr, `{"ok":false,"error":%q}`+"\n", err.Error())
		os.Exit(1)
	}

	// Remove a stale socket from a dead daemon.
	if _, err := os.Stat(sock); err == nil {
		// If the dial succeeds, another daemon owns the socket.
		conn, err := net.Dial("unix", sock)
		if err == nil {
			_ = conn.Close()
			fmt.Fprintf(os.Stderr, `{"ok":false,"error":"daemon already running at %s"}`+"\n", sock)
			os.Exit(1)
		}
		_ = os.Remove(sock)
	}

	// Config precedence: defaults, then config file, then env vars.
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, `{"ok":false,"error":"config: %s"}`+"\n", err)
		os.Exit(1)
	}
	// The app owns the default pair. The agent takes its own.
	config.UseAgentPorts(&cfg)
	_ = config.WriteDefault()
	if err := config.EnsureDirectories(cfg); err != nil {
		fmt.Fprintf(os.Stderr, `{"ok":false,"error":"directories: %s"}`+"\n", err)
		os.Exit(1)
	}

	relayURL, err := url.Parse(cfg.Relay)
	if err != nil {
		fmt.Fprintf(os.Stderr, `{"ok":false,"error":"invalid relay: %s"}`+"\n", err)
		os.Exit(1)
	}

	isFuse := checkfuse.IsFUSEPresent() && !cfg.NoFUSE
	isLocal := cfg.Local

	var logWriter io.Writer = os.Stderr
	if cfg.LogFile != "" {
		f, err := config.OpenLogFile(cfg.LogFile)
		if err == nil {
			logWriter = f
			defer f.Close()
		}
	}
	logger := slog.New(slog.NewTextHandler(logWriter, &slog.HandlerOptions{Level: slog.LevelDebug})).With("component", "kd")

	// KD_PPROF starts a pprof server for heap and goroutine profiles.
	// The debug build tag gates it; a plain build gets a no-op.
	maybeStartPprof(logger)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	daemonCtx = ctx

	kd, err := common.NewKeibiDrop(ctx, logger, isFuse, relayURL,
		cfg.InboundPort, cfg.OutboundPort, cfg.MountPath, cfg.SavePath,
		cfg.PrefetchOnOpen, cfg.PushOnWrite)
	if err != nil {
		fmt.Fprintf(os.Stderr, `{"ok":false,"error":"init failed: %s"}`+"\n", err)
		os.Exit(1) //nolint:gocritic
	}
	kd.IsLocalMode = isLocal
	kd.Surface = "kd" // names this daemon's purchases
	// 0.6.0: what this daemon says it is (KD_KIND=nas on a NAS; headless
	// otherwise), the wizard's answer and the inbox, from the config.
	kd.DeviceKind = "headless"
	if k := os.Getenv("KD_KIND"); k != "" {
		kd.DeviceKind = k
	}
	kd.Usage = cfg.Usage
	kd.Inbox = cfg.InboxPath
	kd.RTCOff = !cfg.RTC
	kd.STUN = cfg.STUN
	codec.SetEnabled(cfg.Compression) // packs for friends that decode, advertises the codecs
	kd.BridgeAddr = cfg.BridgeAddr
	if isLocal {
		// A LAN-only daemon stays off the internet: no leg on the public
		// bridge.
		kd.BridgeAddr = ""
	}
	kd.StrictMode = cfg.StrictMode
	kd.AutoCache = cfg.LiveCollab // live_collab sets macFUSE auto_cache for same-size live edits on macOS.
	kd.PrefetchAutoMB = cfg.PrefetchAutoMB
	kd.ReadAheadWindowMB = cfg.ReadAheadWindowMB
	kd.ScanSharedOnStart = cfg.ScanSharedOnStart
	kd.RescanSharedSeconds = cfg.RescanSharedSeconds
	kd.ShareReadOnly = cfg.ShareReadOnly
	kd.MountReadOnly = cfg.MountReadOnly
	kd.PreserveMetadata = cfg.PreserveMetadata
	for _, warn := range cfg.Warnings() {
		logger.Warn("config flag note", "note", warn)
	}

	// Learn reachability now, not at first connect. The only trigger used to be inside
	// registerRoomToRelay, so a pure joiner never probed and a creator learned during its
	// own window, paying the full direct-accept stall on the first try. The probe caches
	// for probeCacheTTL, which covers the first connect.
	if !isLocal {
		go kd.ProbeInboundReachability(ctx)
	}

	if err := kd.StartIdentity(config.ConfigDir(), cfg.Incognito, common.EnableOpts{
		PassphraseProtect:  cfg.PassphraseProtect,
		PassphraseProvider: promptPassphraseFromTTY,
	}); err != nil {
		b, _ := json.Marshal(errResponse(err.Error()))
		fmt.Fprintln(os.Stderr, string(b))
		os.Exit(1)
	}

	// The daemon waits for the answers to its invites by itself, as the app
	// does. An earlier run may have left invites open: a link lives seven days.
	invites = newDaemonInvites(ctx, kd, logger)
	if len(kd.OpenInvites()) > 0 {
		invites.created()
	}

	kd.OnEvent = func(evt string) {
		select {
		case eventCh <- evt:
		default:
			select {
			case <-eventCh:
			default:
			}
			eventCh <- evt
		}
	}

	if !cfg.Incognito && !isLocal && kd.Identity != nil && kd.AddressBook != nil && kd.AddressBook.Count() > 0 {
		go kd.StartPresenceHeartbeat(ctx) // not in local mode: the heartbeat is a relay round trip
	}

	go kd.Run()

	kd.StartThroughputSampler(ctx)
	// The configured peer, else the one own device saved (ArmAutoConnectAtStart).
	if err := kd.ArmAutoConnectAtStart(ctx, cfg.AutoConnectPeer); err != nil {
		fmt.Fprintf(os.Stderr, `{"ok":false,"warning":"auto_connect_peer: %s"}`+"\n", err)
	}

	ln, err := net.Listen("unix", sock)
	if err != nil {
		fmt.Fprintf(os.Stderr, `{"ok":false,"error":"socket listen: %s"}`+"\n", err)
		os.Exit(1)
	}
	// Only this user can connect to the daemon.
	_ = os.Chmod(sock, 0o600)
	defer ln.Close()
	defer os.Remove(sock)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	fp, _ := kd.ExportFingerprint()
	startData := map[string]any{
		"socket":                sock,
		"fingerprint":           fp,
		"relay":                 cfg.Relay,
		"ip":                    kd.LocalIPv6IP,
		"fuse":                  isFuse,
		"save_path":             cfg.SavePath,
		"mount_path":            cfg.MountPath,
		"share_path":            shareOf(isFuse, cfg.MountPath),
		"log_file":              cfg.LogFile,
		"config_path":           config.ConfigPath(),
		"scan_shared_on_start":  cfg.ScanSharedOnStart,
		"rescan_shared_seconds": cfg.RescanSharedSeconds,
		"auto_connect_peer":     cfg.AutoConnectPeer,
		"share_read_only":       cfg.ShareReadOnly,
		"mount_read_only":       cfg.MountReadOnly,
		"preserve_metadata":     cfg.PreserveMetadata,
		"rtc":                   cfg.RTC,
		"stun":                  cfg.STUN,
		"compression":           cfg.Compression,
	}
	if isLocal {
		addr, _ := common.ShareableLANAddress(kd.InboundPort())
		startData["local_mode"] = true
		startData["local_address"] = addr
	}
	b, _ := json.Marshal(Response{OK: true, Data: mustMarshal(startData)})
	fmt.Println(string(b))

	var wg sync.WaitGroup
	go func() {
		<-sigCh
		logger.Info("Shutting down")
		kd.NotifyDisconnect()
		_ = kd.UnmountFilesystem()
		kd.ShutdownAndWait(shutdownWait) // As in stop: exit after the unmount.
		_ = ln.Close()
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			break // listener closed
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			handleConn(conn, kd, cancel, ln)
		}()
	}
	wg.Wait()
}

func handleConn(conn net.Conn, kd *common.KeibiDrop, cancel context.CancelFunc, ln net.Listener) {
	defer conn.Close()

	scanner := bufio.NewScanner(conn)
	if !scanner.Scan() {
		return
	}

	var req Request
	if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
		writeResponse(conn, errResponse("invalid request JSON"))
		return
	}

	resp := dispatch(kd, req, cancel, ln)
	writeResponse(conn, resp)
}

func dispatch(kd *common.KeibiDrop, req Request, cancel context.CancelFunc, ln net.Listener) Response {
	switch req.Command {
	case "show":
		return cmdShow(kd, req.Args)

	case "register":
		if len(req.Args) < 1 || strings.TrimSpace(req.Args[0]) == "" {
			return errResponse("usage: kd register <fingerprint-or-address>")
		}
		if kd.IsLocalMode {
			err := kd.SetPeerDirectAddress(req.Args[0])
			if err != nil {
				return errResponse(err.Error())
			}
			// The peer's name decides the connect role (the name tiebreak).
			discMu.Lock()
			localPeerName = peerNameFor(req.Args, discoveredPeerMap)
			discMu.Unlock()
			return okResponse(map[string]string{"registered_address": req.Args[0]})
		}
		switch common.ParsePeerInput(req.Args[0]).Kind {
		case common.PeerInputLink, common.PeerInputTyped:
			return errCoded(codeInvalidArgument, "this is an invite, not a code: kd join <link-or-code>")
		}
		if kd.IsOwnCode(req.Args[0]) {
			return errCoded(codeInvalidArgument, common.ErrOwnCode.Error())
		}
		err := kd.AddPeerFingerprint(req.Args[0])
		if err != nil {
			return errResponseFor(err)
		}
		// The code, not the link that carried it.
		return okResponse(map[string]string{"registered": common.NormalizePeerCode(req.Args[0])})

	case "invite":
		if kd.IsLocalMode {
			return Response{OK: false, Error: "invite links are for the internet path; on a local network use discover",
				Code: codeUnsupported}
		}
		args, note := noteFlag(req.Args)
		if form, trust, rest := inviteFlags(args); form != "" {
			inv, err := kd.InviteCreate(form, trust)
			if err != nil {
				return errResponseFor(err)
			}
			if note != "" && kd.InviteSetNote(inv.ID, note) == nil {
				inv.Note = note
			}
			if invites != nil {
				invites.created()
			}
			if len(rest) > 0 && strings.TrimSpace(rest[0]) != "" && inv.Link != "" {
				inv.Link = common.InviteLink("i="+inv.Secret, rest[0])
				inv.QR = inv.Link
			}
			return okResponse(inv)
		}
		fp, err := kd.ExportFingerprint()
		if err != nil {
			return errResponse(err.Error())
		}
		links := common.InviteLinksFor(fp)
		// An origin points the page at a copy of your own.
		if len(req.Args) > 0 && strings.TrimSpace(req.Args[0]) != "" {
			links.Page = common.InviteLink(fp, req.Args[0])
		}
		return okResponse(links)

	case "invite-wait":
		ctx, cancel := context.WithTimeout(daemonCtxOrBackground(), timeoutOrDefault(req, 10*time.Minute))
		defer cancel()
		var ans *common.InviteAnswer
		var err error
		switch {
		case invites == nil:
			ans, err = kd.InviteAwait(ctx)
		case len(kd.OpenInvites()) == 0 && !invites.pending():
			return errResponse("no invite is waiting: call InviteCreate first")
		default:
			// The daemon's own wait took the answer and connected; this
			// call reports it, also an answer that came before the call.
			ans, err = invites.take(ctx)
		}
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return errCoded(codeTimeout, "nobody answered the invite in time")
			}
			return errResponse(err.Error())
		}
		return okResponse(ans)

	case "invite-cancel":
		for _, id := range kd.OpenInvites() {
			if len(req.Args) == 0 || req.Args[0] == id {
				kd.InviteCancel(id)
			}
		}
		if invites != nil {
			invites.cancelled()
		}
		return okResponse(map[string]any{"open": kd.OpenInvites()})

	case "invites":
		// The invites this daemon still waits on, links and codes included,
		// also the ones an earlier run made (they survive a restart).
		return okResponse(map[string]any{"invites": kd.OpenInviteList()})

	case "requests":
		return okResponse(map[string]any{"requests": kd.Requests()})

	case "accept":
		fp := ""
		if len(req.Args) > 0 {
			fp = req.Args[0]
		}
		reqs := kd.Requests()
		if fp == "" && len(reqs) > 0 {
			fp = reqs[0].Fingerprint
		}
		if fp == "" {
			return errCoded(codeNotFound, common.ErrNoSuchRequest.Error())
		}
		if err := kd.AcceptBlocked(fp); err != nil {
			return errResponseFor(err)
		}
		// The accept runs the connect, which blocks: answer now, let
		// wait-connected follow.
		go func() {
			if err := kd.AcceptRequest(fp); err != nil {
				kd.OnEvent("connect_status:" + err.Error())
			}
		}()
		return okResponse(map[string]string{"status": "accepting", "fingerprint": fp})

	case "decline":
		fp := ""
		if len(req.Args) > 0 {
			fp = req.Args[0]
		}
		if err := kd.DeclineRequest(fp); err != nil {
			return errCoded(codeNotFound, err.Error())
		}
		return okResponse(map[string]string{"status": "declined"})

	case "set-name":
		if len(req.Args) < 1 || strings.TrimSpace(strings.Join(req.Args, " ")) == "" {
			return errResponse("usage: kd set-name <name>")
		}
		if err := kd.SetName(strings.Join(req.Args, " ")); err != nil {
			return errResponse(err.Error())
		}
		return okResponse(map[string]string{"name": kd.Name(), "kind": kd.Kind()})

	case "set-kind":
		if len(req.Args) < 1 {
			return errResponse("usage: kd set-kind <desktop|phone|nas|browser|headless>")
		}
		if err := kd.SetDeviceKind(req.Args[0]); err != nil {
			return errResponse(err.Error())
		}
		return okResponse(map[string]string{"name": kd.Name(), "kind": kd.Kind()})

	case "set-usage":
		if len(req.Args) < 1 {
			return errResponse("usage: kd set-usage <mine|friends|work>")
		}
		if err := kd.SetUsage(req.Args[0]); err != nil {
			return errResponse(err.Error())
		}
		if err := config.Update(func(c *config.Config) error { c.Usage = kd.Usage; return nil }); err != nil {
			return errResponse(err.Error())
		}
		return okResponse(map[string]string{"usage": kd.Usage, "new_contacts": kd.DefaultTrust()})

	case "set-trust":
		if len(req.Args) < 2 {
			return errResponse("usage: kd set-trust <contact> <mine|friend>")
		}
		fp, err := kd.ResolveContact(req.Args[0])
		if err != nil {
			return errCoded(codeNotFound, err.Error())
		}
		if err := kd.SetContactTrust(fp, req.Args[1]); err != nil {
			return errResponse(err.Error())
		}
		return okResponse(map[string]string{"fingerprint": fp, "trust": req.Args[1]})

	case "always-accept", "block":
		if len(req.Args) < 2 {
			return errResponse("usage: kd " + req.Command + " <contact> <on|off>")
		}
		fp, err := kd.ResolveContact(req.Args[0])
		if err != nil {
			return errCoded(codeNotFound, err.Error())
		}
		on := req.Args[1] == "on" || req.Args[1] == "true" || req.Args[1] == "1"
		if req.Command == "block" {
			err = kd.SetContactBlocked(fp, on)
		} else {
			err = kd.SetContactAlwaysAccept(fp, on)
		}
		if err != nil {
			return errResponse(err.Error())
		}
		return okResponse(map[string]any{"fingerprint": fp, req.Command: on})

	case "send":
		paths, note := noteFlag(req.Args)
		if len(paths) < 2 {
			return errResponse("usage: kd send <contact> <paths...> [--note <text>]")
		}
		if err := kd.Send(paths[0], paths[1:], note); err != nil {
			// From the error, not its text: "Bob did not answer." is the
			// timeout code (ErrNoAnswer), whatever the friend is called.
			return errResponseFor(err)
		}
		return okResponse(map[string]any{"status": "offered", "files": len(paths) - 1})

	case "offers":
		return okResponse(map[string]any{"offer": kd.Offer(), "inbox": kd.Inbox, "received": kd.InboxEntries()})

	case "tray":
		// The lines the desktop's tray shows, from the same engine call.
		return okResponse(kd.TrayModel())

	case "accept-offer":
		if err := kd.AcceptOffer(); err != nil {
			return errResponse(err.Error())
		}
		return okResponse(map[string]string{"status": "pulling", "inbox": kd.Inbox})

	case "decline-offer":
		if err := kd.DeclineOffer(); err != nil {
			return errResponse(err.Error())
		}
		return okResponse(map[string]string{"status": "declined"})

	case "listen-lan":
		ctx, cancel := context.WithTimeout(daemonCtxOrBackground(), timeoutOrDefault(req, 10*time.Minute))
		defer cancel()
		if err := kd.ListenLAN(ctx); err != nil {
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, common.ErrConnectCancelled) {
				return errCoded(codeTimeout, "nobody tapped this device in time")
			}
			return errResponse(err.Error())
		}
		return okResponse(map[string]string{"status": "connected", "peer_ip": kd.PeerIPv6IP, "mode": string(kd.ConnectionMode)})

	case "discover":
		return cmdDiscover(kd)

	case "connect-lan":
		if len(req.Args) < 2 {
			return errResponse("usage: connect-lan <peer-name> <peer-addr>")
		}
		peerName := req.Args[0]
		peerAddr := req.Args[1]
		if peerName == "" {
			return errResponse("usage: connect-lan <peer-name> <peer-addr>")
		}
		kd.IsLocalMode = true
		if err := kd.SetPeerDirectAddress(peerAddr); err != nil {
			return errResponse(err.Error())
		}
		// Tiebreak on the advertised daemonDisc name, not a throwaway instance.
		// A name the peer never saw lets both sides pick the same role and deadlock.
		discMu.Lock()
		disc := daemonDisc
		discMu.Unlock()
		myName := ""
		if disc != nil {
			myName = disc.Name()
		} else {
			tmp := discovery.New(kd.InboundPort(), slog.Default())
			myName = tmp.Name()
			tmp.Stop()
		}
		if common.DecideLocalRole(myName, peerName, peerAddr) {
			return cmdCreateOrJoin(kd, "create")
		}
		return cmdCreateOrJoin(kd, "join")

	case "create":
		if req.TimeoutS > 0 {
			return runBoundedConnect(kd, timeoutOrDefault(req, defaultConnectTimeout), kd.CreateRoom)
		}
		return cmdCreateOrJoin(kd, "create")

	case "join":
		if len(req.Args) > 0 && strings.TrimSpace(req.Args[0]) != "" {
			return cmdJoinInvite(kd, req)
		}
		if req.TimeoutS > 0 {
			return runBoundedConnect(kd, timeoutOrDefault(req, defaultConnectTimeout), kd.JoinRoom)
		}
		return cmdCreateOrJoin(kd, "join")

	case "connect":
		if req.TimeoutS > 0 && !kd.IsLocalMode {
			return runBoundedConnect(kd, timeoutOrDefault(req, defaultConnectTimeout), kd.Connect)
		}
		return cmdConnect(kd)

	// Agent surface. These are additive: the verbs above keep their exact
	// shapes and blocking behavior.

	case "connect-timeout":
		return runConnectWithTimeout(kd, timeoutOrDefault(req, defaultConnectTimeout))

	case "wait-connected":
		return cmdWaitConnected(kd, timeoutOrDefault(req, defaultConnectTimeout))

	case "pull-async":
		return cmdPullAsync(kd, req.Args)

	case "transfer-status":
		return cmdTransferStatus(kd, req.Args)

	case "transfers":
		return cmdTransfers(kd)

	case "mount-info":
		return cmdMountInfo(kd)

	case "wait-mount":
		return cmdWaitMount(kd, timeoutOrDefault(req, defaultConnectTimeout))

	case "add":
		if len(req.Args) < 1 {
			return errResponse("usage: kd add <filepath>")
		}
		path := filepath.Clean(req.Args[0])
		if st, err := os.Stat(path); err == nil && st.IsDir() {
			return errCoded(codeInvalidArgument, path+" is a folder, and kd add takes one file. "+
				"To share a folder, copy it into the Teleport mount (a daemon started without KD_NO_FUSE).")
		}
		if err := kd.AddFile(path); err != nil {
			return errResponseFor(err)
		}
		return okResponse(map[string]string{"added": req.Args[0]})

	case "list":
		return cmdList(kd)

	case "pull":
		if len(req.Args) < 1 {
			return errResponse("usage: kd pull <remote-name> [local-path]")
		}
		remoteName := req.Args[0]
		localPath := remoteName
		if len(req.Args) >= 2 {
			localPath = filepath.Clean(req.Args[1])
		}
		// "to" is where the file landed: another name when the folder ignores
		// case and holds a file of the same name in another case.
		to, err := kd.PullFileTo(remoteName, localPath)
		if err != nil {
			return errResponseFor(err)
		}
		return okResponse(map[string]string{"pulled": remoteName, "to": to})

	case "bench-pull":
		if len(req.Args) < 1 {
			return errResponse("usage: kd bench-pull <remote-name> [local-path]")
		}
		remoteName := req.Args[0]
		localPath := filepath.Clean(filepath.Join(os.TempDir(), "kd-bench-"+filepath.Base(remoteName)))
		if len(req.Args) >= 2 {
			localPath = filepath.Clean(req.Args[1])
		}
		kd.SyncTracker.RemoteFilesMu.RLock()
		f, ok := kd.SyncTracker.RemoteFiles[remoteName]
		if !ok {
			f, ok = kd.SyncTracker.RemoteFiles["/"+remoteName]
		}
		var fileSize uint64
		if ok {
			fileSize = f.Size
		}
		kd.SyncTracker.RemoteFilesMu.RUnlock()
		start := time.Now()
		pullErr := kd.PullFile(remoteName, localPath)
		elapsed := time.Since(start)
		var actualSize int64
		if fi, statErr := os.Stat(localPath); statErr == nil {
			actualSize = fi.Size()
		}
		_ = os.Remove(localPath)
		_ = os.Remove(localPath + ".kdbitmap")
		transferred := uint64(actualSize)
		if transferred == 0 {
			transferred = fileSize
		}
		mbps := float64(transferred) / elapsed.Seconds() / (1024 * 1024)
		result := map[string]any{
			"file":        remoteName,
			"size":        fileSize,
			"transferred": transferred,
			"duration":    elapsed.String(),
			"mb_per_s":    fmt.Sprintf("%.1f", mbps),
			"mode":        kd.ConnectionMode,
		}
		if pullErr != nil {
			result["error"] = pullErr.Error()
		}
		return okResponse(result)

	case "status":
		return cmdStatus(kd)

	case "disconnect":
		kd.CancelPendingConnect()
		discMu.Lock()
		disc := daemonDisc
		daemonDisc = nil
		discMu.Unlock()
		if disc != nil {
			disc.Stop()
		}
		kd.NotifyDisconnect()
		_ = kd.UnmountFilesystem()
		kd.Stop()
		fp, _ := kd.ExportFingerprint()
		return okResponse(map[string]string{
			"status":          "disconnected",
			"new_fingerprint": fp,
		})

	case "export-logs":
		dest := sanitizedLogName
		if len(req.Args) > 0 {
			dest = req.Args[0]
		}
		logCfg, err := config.Load()
		if err != nil {
			return errResponse(err.Error())
		}
		if err := common.SanitizeLogsToFile(logCfg.LogFile, dest); err != nil {
			return errResponse(err.Error())
		}
		return okResponse(map[string]string{"path": dest})

	case "contacts":
		if kd.AddressBook == nil {
			return errResponse("no address book (incognito mode)")
		}
		contacts := kd.AddressBook.List()
		type contactInfo struct {
			Name        string `json:"name"`
			Fingerprint string `json:"fingerprint"`
			Online      bool   `json:"online"`
			LastSeen    string `json:"last_seen,omitempty"`
			// 0.6.0: the trust level and the two switches, what the contact
			// said about itself, and its safety words.
			Trust        string `json:"trust,omitempty"`
			Kind         string `json:"kind,omitempty"`
			TheirName    string `json:"their_name,omitempty"`
			AlwaysAccept bool   `json:"always_accept,omitempty"`
			Blocked      bool   `json:"blocked,omitempty"`
			SafetyWords  string `json:"safety_words,omitempty"`
		}
		out := make([]contactInfo, len(contacts))
		for i, c := range contacts {
			ci := contactInfo{
				Name:         c.Name,
				Fingerprint:  c.Fingerprint,
				Online:       kd.CheckContactPresence(c.Fingerprint),
				Trust:        c.Trust,
				Kind:         c.Kind,
				TheirName:    c.TheirName,
				AlwaysAccept: c.AlwaysAccept,
				Blocked:      c.Blocked(),
				SafetyWords:  common.SafetyWordsString(c.Fingerprint),
			}
			if !c.LastSeen.IsZero() {
				ci.LastSeen = c.LastSeen.Format(time.RFC3339)
			}
			out[i] = ci
		}
		return okResponse(out)

	case "add-contact":
		if len(req.Args) < 2 {
			return errResponse("usage: kd add-contact <name> <fingerprint>")
		}
		if kd.AddressBook == nil {
			return errResponse("no address book (incognito mode)")
		}
		name := req.Args[0]
		fp := strings.Join(req.Args[1:], "")
		if err := kd.AddressBook.Add(name, fp); err != nil {
			return errResponse(err.Error())
		}
		if err := kd.AddressBook.Save(); err != nil {
			return errResponse(err.Error())
		}
		kd.ContactAdded()
		return okResponse(map[string]string{"added": name})

	case "remove-contact":
		if len(req.Args) < 1 {
			return errResponse("usage: kd remove-contact <fingerprint>")
		}
		if kd.AddressBook == nil {
			return errResponse("no address book (incognito mode)")
		}
		if err := kd.AddressBook.Remove(req.Args[0]); err != nil {
			return errResponse(err.Error())
		}
		if err := kd.AddressBook.Save(); err != nil {
			return errResponse(err.Error())
		}
		return okResponse(map[string]string{"removed": req.Args[0]})

	case "quick-connect":
		if len(req.Args) < 1 {
			return errResponse("usage: kd quick-connect <fingerprint>")
		}
		go func() {
			_ = kd.ConnectToContact(req.Args[0])
		}()
		return okResponse(map[string]string{"status": "connecting"})

	case "save-contact":
		if len(req.Args) < 1 || strings.TrimSpace(req.Args[0]) == "" {
			return errResponse("usage: kd save-contact <name>")
		}
		if err := kd.SaveCurrentPeerAsContact(req.Args[0]); err != nil {
			return errResponse(err.Error())
		}
		out := map[string]string{"saved": req.Args[0]}
		// Arm by fingerprint: it names the device whatever it is called.
		armWith := req.Args[0]
		if fp, err := kd.GetPeerFingerprint(); err == nil && fp != "" {
			armWith = fp
		}
		if peer, err := armAutoConnect(kd, armWith); err != nil {
			out["auto_connect_error"] = err.Error()
		} else if peer != "" {
			out["auto_connect"] = peer
		}
		return okResponse(out)

	case "unshare":
		if len(req.Args) < 1 {
			return errResponse("usage: kd unshare <filename>")
		}
		if err := kd.UnshareFile(req.Args[0]); err != nil {
			return errResponse(err.Error())
		}
		return okResponse(map[string]string{"unshared": req.Args[0]})

	case "add-as":
		if len(req.Args) < 2 {
			return errResponse("usage: kd add-as <local-path> <remote-name>")
		}
		if err := kd.AddFileAs(filepath.Clean(req.Args[0]), req.Args[1]); err != nil {
			return errResponse(err.Error())
		}
		return okResponse(map[string]string{
			"added":       req.Args[0],
			"remote_name": req.Args[1],
		})

	case "cancel-download":
		if len(req.Args) < 1 {
			return errResponse("usage: kd cancel-download <name>")
		}
		if err := kd.CancelDownload(req.Args[0]); err != nil {
			return errResponse(err.Error())
		}
		return okResponse(map[string]string{"cancelled": req.Args[0]})

	case "progress":
		if len(req.Args) < 1 {
			return errResponse("usage: kd progress <name>")
		}
		p := kd.GetDownloadProgress(req.Args[0])
		return okResponse(map[string]any{
			"name":     req.Args[0],
			"progress": int(p * 100),
		})

	case "poll-event":
		select {
		case evt := <-eventCh:
			return okResponse(map[string]string{"event": evt})
		default:
			return okResponse(map[string]string{"event": ""})
		}

	case "tokens":
		sub := "list"
		if len(req.Args) > 0 {
			sub = req.Args[0]
		}
		switch sub {
		case "add":
			if len(req.Args) != 2 {
				return errResponse("usage: tokens add <code>")
			}
			gb, err := kd.TokensAdd(req.Args[1])
			if err != nil {
				return errResponse(err.Error())
			}
			return okResponse(map[string]any{
				"added_gb": gb,
				"warning":  "this code is like cash: anyone holding it can spend it, and it cannot be recovered if lost",
			})
		case "balance":
			return okResponse(map[string]any{"chains": kd.TokensRefreshBalances(), "credit": kd.TokensCreditStatus(), "buy_url": common.TokensBuyURL})
		case "list":
			return okResponse(map[string]any{"chains": kd.TokensSummaries(), "credit": kd.TokensCreditStatus(), "buy_url": common.TokensBuyURL})
		case "codes":
			return okResponse(map[string]any{
				"chains":  kd.TokensCodes(),
				"warning": "these codes are like cash: anyone holding one can spend it. Keep them out of logs and shared transcripts",
			})
		case "buy":
			return okResponse(map[string]any{
				"url":  kd.TokensBuyStart(),
				"note": "open the url and pay; the code adds itself while this daemon runs, then a tokens_added event fires",
			})
		default:
			return errResponse("usage: tokens [list|add <code>|balance|codes|buy]")
		}

	case "incognito":
		if len(req.Args) < 1 {
			if kd.Incognito {
				return okResponse(map[string]string{"incognito": "true"})
			}
			return okResponse(map[string]string{"incognito": "false"})
		}
		enable := req.Args[0] == "true" || req.Args[0] == "1" || req.Args[0] == "on"
		newFP, err := kd.ToggleIncognito(enable, config.ConfigDir())
		if err != nil {
			return errResponse(err.Error())
		}
		fp := newFP
		if fp == "" {
			fp, _ = kd.ExportFingerprint()
		}
		return okResponse(map[string]string{
			"incognito":   fmt.Sprintf("%v", enable),
			"fingerprint": fp,
		})

	case "peer-info":
		pfp, _ := kd.GetPeerFingerprint()
		pver, pcaps, pname, pkind := kd.PeerProtocol()
		data := map[string]any{
			"peer_fingerprint": pfp,
			"peer_ip":          kd.PeerIPv6IP,
			"connection_mode":  kd.ConnectionMode,
			"rtc_lane":         kd.RTCLane(), // a direct session on WebRTC data channels (a browser friend)
			"quic_lane":        kd.QUICLaneStatus(),
			"bridges":          kd.BridgeList(), // the relay's walk list for this connect, the pick first (0.6.0)
			"peer_persistent":  kd.IsPeerPersistent(),
			// What the peer said about itself (protocol 0.6.0): version 1 for a
			// 0.5.0 or 0.5.1 peer, which sends none of these; the compat
			// matrix reads them.
			"peer_version": pver,
			"peer_caps":    pcaps,
			"peer_name":    pname,
			"peer_kind":    pkind,
			"safety_words": common.SafetyWordsString(pfp),
		}
		if kd.AddressBook != nil && pfp != "" && pfp != "TOFU" {
			data["peer_is_contact"] = kd.AddressBook.Lookup(pfp) != nil
		}
		return okResponse(data)

	case "version":
		return okResponse(map[string]string{
			"version": common.Version,
			"commit":  common.CommitHash,
		})

	case "sanitize-logs":
		dest := sanitizedLogName
		if len(req.Args) > 0 {
			dest = req.Args[0]
		}
		logCfg, err := config.Load()
		if err != nil {
			return errResponse(err.Error())
		}
		if err := common.SanitizeLogsToFile(logCfg.LogFile, dest); err != nil {
			return errResponse(err.Error())
		}
		return okResponse(map[string]string{"path": dest})

	case "config-path":
		return okResponse(map[string]string{"path": config.ConfigPath()})

	case "log-path":
		cfg, _ := config.Load()
		return okResponse(map[string]string{"path": cfg.LogFile})

	case "file-size":
		if len(req.Args) < 1 {
			return errResponse("usage: kd file-size <name>")
		}
		name := req.Args[0]
		kd.SyncTracker.RemoteFilesMu.RLock()
		f, ok := kd.SyncTracker.RemoteFiles[name]
		if !ok {
			f, ok = kd.SyncTracker.RemoteFiles["/"+name]
		}
		kd.SyncTracker.RemoteFilesMu.RUnlock()
		if !ok {
			return errResponse("file not found: " + name)
		}
		return okResponse(map[string]any{"name": name, "size": f.Size})

	case "local-file-path":
		if len(req.Args) < 1 {
			return errResponse("usage: kd local-file-path <name>")
		}
		name := req.Args[0]
		kd.SyncTracker.LocalFilesMu.RLock()
		f, ok := kd.SyncTracker.LocalFiles[name]
		kd.SyncTracker.LocalFilesMu.RUnlock()
		if !ok {
			return errResponse("file not found: " + name)
		}
		return okResponse(map[string]string{"name": name, "path": f.RealPathOfFile})

	case "stop", "quit":
		discMu.Lock()
		disc := daemonDisc
		daemonDisc = nil
		discMu.Unlock()
		if disc != nil {
			disc.Stop()
		}
		kd.NotifyDisconnect()
		_ = kd.UnmountFilesystem()
		// Answer after the Run loop has unmounted and closed the listener. The
		// answer used to come first, the process left mid-unmount, and the next
		// kd start on the same port failed with "address already in use".
		kd.ShutdownAndWait(shutdownWait)
		go func() {
			_ = ln.Close()
		}()
		return okResponse(map[string]string{"status": "stopped"})

	default:
		return errResponse(fmt.Sprintf("unknown command: %s", req.Command))
	}
}

// isShowAll reports whether `kd show <args>` should show every field.
// Both `kd show` (no args) and `kd show all` qualify.
func isShowAll(args []string) bool {
	return len(args) == 0 || (len(args) == 1 && args[0] == "all")
}

func cmdShow(kd *common.KeibiDrop, args []string) Response {
	data := map[string]string{}

	showAll := isShowAll(args)

	what := ""
	if len(args) > 0 {
		what = strings.Join(args, " ")
	}

	if showAll || what == "fingerprint" {
		if kd.IsLocalMode {
			addr, err := common.ShareableLANAddress(kd.InboundPort())
			if err != nil {
				return errResponse(err.Error())
			}
			data["local_address"] = addr
		} else {
			fp, err := kd.ExportFingerprint()
			if err != nil {
				return errResponse(err.Error())
			}
			data["fingerprint"] = fp
			links := common.InviteLinksFor(fp)
			data["invite_link"] = links.Page
			data["web_link"] = links.Web
			data["app_link"] = links.App
			// 0.6.0: what a friend sees next to the code.
			data["name"] = kd.Name()
			data["kind"] = kd.Kind()
			data["safety_words"] = common.SafetyWordsString(fp)
		}
	}
	if showAll || what == "ip" {
		data["ip"] = kd.LocalIPv6IP
		data["ipv4"] = kd.PublicIPv4()
	}
	if showAll || what == "peer" || what == "peer fingerprint" {
		pfp, _ := kd.GetPeerFingerprint()
		data["peer_fingerprint"] = pfp
	}
	if showAll || what == "peer ip" {
		data["peer_ip"] = kd.PeerIPv6IP
		data["peer_ipv4"] = kd.PeerIPv4IP
	}
	if showAll || what == "relay" {
		data["relay"] = kd.RelayEndoint.String()
	}
	if showAll || what == "status" {
		data["connected"] = fmt.Sprintf("%v", kd.IsRunning())
		data["connection_status"] = kd.ConnectionStatus()
	}
	if showAll || what == "config" {
		cfg, _ := config.Load()
		// The daemon shifted off the app's pair at startup. Report what it uses,
		// not what the file says.
		config.UseAgentPorts(&cfg)
		data["config_path"] = config.ConfigPath()
		data["relay"] = cfg.Relay
		data["save_path"] = cfg.SavePath
		data["mount_path"] = cfg.MountPath
		data["share_path"] = filesystem.SharePath(cfg.MountPath)
		data["log_file"] = cfg.LogFile
		data["inbound_port"] = fmt.Sprintf("%d", kd.InboundPort())
		data["outbound_port"] = fmt.Sprintf("%d", cfg.OutboundPort)
		data["bridge_addr"] = cfg.BridgeAddr
		data["no_fuse"] = fmt.Sprintf("%v", cfg.NoFUSE)
		data["strict_mode"] = fmt.Sprintf("%v", cfg.StrictMode)
		// What runs now, as kd incognito says: a toggle does not change the file,
		// and it keeps the saved identity loaded.
		data["incognito"] = fmt.Sprintf("%v", kd.Incognito)
		data["inbox_path"] = kd.Inbox
		data["usage"] = kd.Usage
		if kd.Identity != nil && !kd.Incognito {
			data["identity_mode"] = "persistent"
		} else {
			data["identity_mode"] = "ephemeral"
		}
	}

	if len(data) == 0 {
		return errResponse(fmt.Sprintf("unknown show target: %s", what))
	}
	return okResponse(data)
}

func cmdDiscover(kd *common.KeibiDrop) Response {
	kd.IsLocalMode = true

	// Start discovery once and keep it running. Rustbridge and mobile do the same.
	discMu.Lock()
	firstRun := daemonDisc == nil
	if firstRun {
		daemonDisc = discovery.New(kd.InboundPort(), slog.Default())
		daemonDisc.SetIdentity(kd.Name(), kd.Kind())
		_ = daemonDisc.Start()
	}
	disc := daemonDisc
	discMu.Unlock()

	if firstRun {
		// The first call waits for beacons.
		time.Sleep(6 * time.Second)
	} else {
		// Later calls only refresh the list, so wait less.
		time.Sleep(2 * time.Second)
	}

	peers := disc.Peers()
	if len(peers) == 0 {
		time.Sleep(4 * time.Second)
		peers = disc.Peers()
	}

	myName := disc.Name()
	newMap := make(map[string]string, len(peers))
	result := make([]map[string]string, 0, len(peers))
	for _, p := range peers {
		newMap[p.Addr] = p.Name
		result = append(result, map[string]string{
			"name":         p.Name,
			"addr":         p.Addr,
			"display_name": p.DisplayName,
			"kind":         p.Kind,
			"label":        p.Label(),
		})
	}

	discMu.Lock()
	localMyName = myName
	discoveredPeerMap = newMap
	discMu.Unlock()

	return okResponse(map[string]any{
		"my_name": myName,
		"peers":   result,
	})
}

// noPeerRegistered answers a connect verb that has nothing to dial. Without it
// the daemon waits the full connect timeout for a code that never comes.
func noPeerRegistered(kd *common.KeibiDrop) *Response {
	if fp, _ := kd.GetPeerFingerprint(); fp != "" || kd.IsLocalMode {
		return nil
	}
	r := errResponse("no peer registered. usage: kd register <code>, then kd connect")
	return &r
}

func cmdCreateOrJoin(kd *common.KeibiDrop, mode string) Response {
	if r := noPeerRegistered(kd); r != nil {
		return *r
	}
	if kd.OpInProgress.Add(1) != 1 {
		kd.OpInProgress.Add(-1)
		return errResponse("create/join already in progress")
	}
	defer kd.OpInProgress.Add(-1)

	var err error
	if mode == "create" {
		err = kd.CreateRoom()
	} else {
		err = kd.JoinRoom()
	}
	if err != nil {
		return errResponse(err.Error())
	}

	return okResponse(map[string]string{
		"status":  "connected",
		"peer_ip": kd.PeerIPv6IP,
	})
}

// peerNameFor is the name register keeps for the role tiebreak: the one given
// after the address, else the one discovery saw there, else none. An explicit
// name wins over a discovery that can be stale.
func peerNameFor(args []string, discovered map[string]string) string {
	if len(args) >= 2 && strings.TrimSpace(args[1]) != "" {
		return strings.TrimSpace(args[1])
	}
	if len(args) >= 1 {
		return discovered[args[0]]
	}
	return ""
}

func cmdConnect(kd *common.KeibiDrop) Response {
	if r := noPeerRegistered(kd); r != nil {
		return *r
	}
	if kd.OpInProgress.Add(1) != 1 {
		kd.OpInProgress.Add(-1)
		return errResponse("operation already in progress")
	}
	defer kd.OpInProgress.Add(-1)

	// In local mode, use the name tiebreak. Mobile and the Rust UI use the same rule.
	// The fingerprint tiebreak in Connect() does not work with TOFU.
	discMu.Lock()
	myName, peerName := localMyName, localPeerName
	discMu.Unlock()
	if kd.IsLocalMode && myName != "" && peerName != "" {
		if common.DecideLocalRole(myName, peerName, kd.PeerIPv6IP) {
			if err := kd.CreateRoom(); err != nil {
				return errResponse(err.Error())
			}
		} else {
			if err := kd.JoinRoom(); err != nil {
				return errResponse(err.Error())
			}
		}
		return okResponse(map[string]string{
			"status":  "connected",
			"peer_ip": kd.PeerIPv6IP,
			"mode":    string(kd.ConnectionMode),
		})
	}

	if err := kd.Connect(); err != nil {
		return errResponse(err.Error())
	}

	return okResponse(map[string]string{
		"status":  "connected",
		"peer_ip": kd.PeerIPv6IP,
		"mode":    string(kd.ConnectionMode),
	})
}

func cmdList(kd *common.KeibiDrop) Response {
	type fileInfo struct {
		Name   string `json:"name"`
		Size   uint64 `json:"size"`
		Path   string `json:"path"`
		Source string `json:"source"` // "local" or "remote"
	}

	kd.SyncTracker.PruneStaleLocalFiles()

	var files []fileInfo

	kd.SyncTracker.LocalFilesMu.RLock()
	for k, v := range kd.SyncTracker.LocalFiles {
		files = append(files, fileInfo{
			Name:   k,
			Size:   v.Size,
			Path:   v.RealPathOfFile,
			Source: "local",
		})
	}
	kd.SyncTracker.LocalFilesMu.RUnlock()

	kd.SyncTracker.RemoteFilesMu.RLock()
	for k, v := range kd.SyncTracker.RemoteFiles {
		files = append(files, fileInfo{
			Name:   k,
			Size:   v.Size,
			Path:   v.RealPathOfFile,
			Source: "remote",
		})
	}
	kd.SyncTracker.RemoteFilesMu.RUnlock()

	if files == nil {
		files = []fileInfo{}
	}
	return okResponse(map[string]any{"files": files})
}

func cmdStatus(kd *common.KeibiDrop) Response {
	fp, _ := kd.ExportFingerprint()
	pfp, _ := kd.GetPeerFingerprint()

	data := map[string]any{
		"running":           kd.IsRunning(),
		"connection_status": kd.ConnectionStatus(),
		"fingerprint":       fp,
		"peer_fingerprint":  pfp,
		"ip":                kd.LocalIPv6IP,
		"peer_ip":           kd.PeerIPv6IP,
		"ipv4":              kd.PublicIPv4(),
		"peer_ipv4":         kd.PeerIPv4IP,
		"connection_mode":   kd.ConnectionMode,
		"rtc_lane":          kd.RTCLane(),
		"quic_lane":         kd.QUICLaneStatus(),
		"quic_inbound":      kd.QUICInboundAccepted(),
		"reveals":           kd.RevealHealth(),
		"relay":             kd.RelayEndoint.String(),
		"fuse":              kd.IsFUSE,
		"mount_path":        kd.ToMount,
		"share_path":        kd.SharePath(),
		"teleport_friend":   kd.TeleportFriend(), // whose files share_path shows, also while they are away
		"save_path":         kd.ToSave,
		"writer_epoch":      kd.WriterEpoch(),
		"bridge":            kd.BridgeInfo(),
		"bridges":           kd.BridgeList(), // the relay's walk list for this connect, the pick first (0.6.0)
		"credit":            kd.TokensCreditStatus(),
		"compression":       kd.CompressionStatus(),
	}

	st := kd.SessionState()
	data["state"] = st.State
	data["state_text"] = st.Text
	data["mount_ready"] = st.MountReady
	// Why the folder could not be mounted; "" in every state but mount_failed.
	data["mount_error"] = st.MountError
	data["throttled"] = st.Throttled
	data["disk_low"] = st.DiskLow
	// This clock minus the friend's in ms; null until measured.
	data["clock_skew_ms"] = st.ClockSkewMs
	data["throughput"] = map[string]any{
		"recv_bps": st.RecvBps,
		"sent_bps": st.SentBps,
		"window":   "last second",
	}
	if st.State == common.StateReconnecting {
		data["reconnect"] = map[string]int{"attempt": st.Attempt, "max_attempts": st.MaxAttempts}
	}

	kd.SyncTracker.LocalFilesMu.RLock()
	data["local_files"] = len(kd.SyncTracker.LocalFiles)
	kd.SyncTracker.LocalFilesMu.RUnlock()

	kd.SyncTracker.RemoteFilesMu.RLock()
	data["remote_files"] = len(kd.SyncTracker.RemoteFiles)
	kd.SyncTracker.RemoteFilesMu.RUnlock()

	// Non-zero means the peer refused local changes, so this mount shows bytes
	// the peer does not hold.
	data["peer_refused_writes"] = kd.PeerRefusedWrites()

	// Per-conn counters die when a reconnect or lane change replaces the
	// connection. The totals survive replacement; quote those for a session.
	sent, recv := kd.WireStats()
	totalSent, totalRecv := kd.WireStatsTotal()
	data["wire"] = map[string]any{
		"bytes_sent":       sent,
		"bytes_recv":       recv,
		"since":            "current connections",
		"total_bytes_sent": totalSent,
		"total_bytes_recv": totalRecv,
		"total_since":      "daemon start",
	}

	return okResponse(data)
}

// --- Client ---

// extractTimeoutFlag pulls a leading or trailing --timeout=<seconds> (or
// --timeout <seconds>) out of args and returns the rest. Parsing here rather
// than with the flag package keeps every existing positional argument working
// exactly as before.
func extractTimeoutFlag(args []string) (rest []string, timeoutS int) {
	rest = make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case strings.HasPrefix(a, "--timeout="):
			if n, err := strconv.Atoi(strings.TrimPrefix(a, "--timeout=")); err == nil && n > 0 {
				timeoutS = n
			}
		case a == "--timeout" && i+1 < len(args):
			if n, err := strconv.Atoi(args[i+1]); err == nil && n > 0 {
				timeoutS = n
			}
			i++
		default:
			rest = append(rest, a)
		}
	}
	return rest, timeoutS
}

func runClient(cmd string, args []string) {
	os.Exit(clientExitCode(cmd, args))
}

// clientExitCode returns instead of exiting so the connection's defer runs.
func clientExitCode(cmd string, args []string) int {
	args, timeoutS := extractTimeoutFlag(args)
	if cwd, err := os.Getwd(); err == nil {
		args = absLocalPaths(cmd, args, cwd)
	}

	sock, err := socketPath()
	if err != nil {
		fmt.Fprintf(os.Stderr, `{"ok":false,"error":%q,"code":%q}`+"\n", err.Error(), codeInternal)
		return exitInternal
	}
	conn, err := net.Dial("unix", sock)
	if err != nil {
		if cmd == "version" {
			printVersion(true)
			return 0
		}
		fmt.Fprintf(os.Stderr,
			`{"ok":false,"error":"daemon not running (socket: %s). Start it with: kd start","code":%q}`+"\n",
			sock, codeNotConnected)
		return exitNotConnected
	}
	defer conn.Close()

	req := Request{Command: cmd, Args: args, TimeoutS: timeoutS}
	b, _ := json.Marshal(req)
	_, _ = fmt.Fprintf(conn, "%s\n", b)

	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 1024*1024), 1024*1024) // 1MB buffer for large responses
	if !scanner.Scan() {
		fmt.Fprintf(os.Stderr,
			`{"ok":false,"error":"no response from daemon","code":%q}`+"\n", codeInternal)
		return exitInternal
	}

	line := scanner.Text()
	fmt.Println(line)

	// Exit codes are the whole point of this surface: a script must branch
	// without parsing JSON. An unparseable line is itself a failure.
	var resp Response
	if err := json.Unmarshal([]byte(line), &resp); err != nil {
		return exitInternal
	}
	if !resp.OK {
		return exitCodeFor(resp.Code)
	}
	return 0
}

// --- Helpers ---

// isLoopbackAddr reports whether addr binds only the loopback interface.
// This keeps the KD_PPROF debug endpoint off external interfaces.
func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func writeResponse(conn net.Conn, resp Response) {
	b, _ := json.Marshal(resp)
	_, _ = fmt.Fprintf(conn, "%s\n", b)
}

func mustMarshal(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

func printHelp() {
	help := `kd - KeibiDrop CLI for agents

USAGE:
  kd start                       Start daemon (foreground). Configure via env vars.
  kd stop                        Shutdown daemon.
  kd show [what]                 Show info (fingerprint, ip, peer, relay, status, config, or all).
  kd register <fingerprint>      Register peer's fingerprint. Takes an invite link too.
  kd invite [origin]             Your code as links a person can open. Give an
                                 origin to point the page at a copy of your own.
  kd connect                     Connect (auto role via fingerprint tiebreak).
  kd create                      Advanced: force the creator role. connect picks it for you.
  kd join                        Advanced: force the joiner role. connect picks it for you.
  kd add <filepath>              Share a file with the peer.
  kd add-as <path> <remote-name> Share with a custom remote name.
  kd unshare <filename>          Stop sharing a file (keeps it on disk).
  kd list                        List all shared files (local + remote).
  kd pull <name> [local-path]    Download a remote file.
  kd cancel-download <name>      Pause/cancel an active download.
  kd progress <name>             Download progress (0-100).
  kd status                      Connection status and session info.
  kd peer-info                   Peer details and connection mode.
  kd poll-event                  Pop next event from the event queue.
  kd disconnect                  Disconnect and reset session.
  kd contacts                    List saved contacts (with online status).
  kd add-contact <name> <fp>     Save a contact.
  kd remove-contact <fp>         Remove a saved contact.
  kd quick-connect <fp>          Connect to a saved contact (1-click).
  kd save-contact <name>         Save current peer as contact.
  kd set-name <name>             The name friends see next to your safety words.
  kd set-usage <mine|friends|work>  The first-run answer: what new contacts default to.
  kd invite --link|--code|--qr [--mine] [--note NAME]  A one-sided invite: the
                                 other person opens it and nobody pastes a second
                                 code. One is open at a time: a new one closes the
                                 last ("replaced"). --mine: a device of yours, no
                                 prompt (links only). --note: who it is for, kept here.
  kd invite-wait                 Print the next answer to an open invite (--timeout). The
                                 daemon waits for answers and connects without it.
  kd invites                     The invite that waits, with its link or code and
                                 its note; it survives a restart of the daemon.
  kd join [--mine] <link-or-code>  Open an invite and connect. A full code works too.
                                 The inviter is saved as a friend; --mine: it is
                                 a device of yours, whatever the invite asks for.
  kd requests                    Requests waiting for an answer.
  kd accept [fp] / kd decline [fp]  Answer one (the oldest without fp).
  kd set-trust <contact> <mine|friend>  Devices of yours skip the prompts.
  kd always-accept <contact> on|off     A friend who never prompts.
  kd block <contact> on|off      Drop everything from a contact.
  kd send <contact> <paths...> [--note <text>]  Send files as one offer.
  kd offers                      The offer waiting, and what the inbox holds.
  kd tray                        The lines the desktop's tray shows (status, speed, offer, requests).
  kd accept-offer / kd decline-offer    Pull the offer into the inbox, or not.
  kd listen-lan                  Wait for a nearby device to tap this one (--timeout).
  kd incognito [on|off]          Query or toggle incognito mode.
  kd tokens [list]               Relay credit chains and balance (JSON); codes masked.
  kd tokens add <code>           Paste a prepaid relay token code.
  kd tokens balance              Refresh balances from the relay.
  kd tokens codes                The full codes, for a backup. Each one is like cash.
  kd feedback [--stars 1-5] [words]  Tell the developers how it went. Either part is enough.
  kd version                     Show version and commit hash. Works without the daemon; --version too.
  kd update-check [--force]      Ask keibidrop.com once a day for the newest version
                                 (--force asks now): newer, download_url or hint. No daemon needed.
  kd export-logs [dest]          Export sanitized logs.
  kd sanitize-logs [dest]        Alias for export-logs.
  kd config-path                 Show config file path.
  kd log-path                    Show log file path.
  kd file-size <name>            Get remote file size.
  kd local-file-path <name>      Get local file real path.
  kd bench-pull <name> [path]    Benchmark: pull file, report MB/s, cleanup.
  kd help                        Show this help.

AGENT SURFACE (non-interactive; every verb below is additive):
  kd connect-timeout             connect, but give up after --timeout seconds.
                                 Use this, not create/join: connect compares the
                                 two fingerprints and derives the same role split
                                 on both machines, so neither side is told which
                                 one it is.
  kd wait-connected              Block until the session is healthy.
  kd pull-async <name> [path]    Start a download, return a transfer_id at once.
  kd transfer-status <id>        Poll one transfer: done, bytes, total, error.
  kd transfers                   List every transfer this daemon started.
  kd mount-info                  Where the peer's files are readable, and if live.
  kd wait-mount                  Block until the FUSE mount is live.
  kd mcpfs help                  An MCP server as a folder of files (experimental).

  --timeout=<seconds>            Cap any blocking verb. Default 60.

EXIT CODES (branch on these, not on the message text):
  0 ok            2 not_connected   4 not_found        6 busy
  1 internal      3 timeout         5 invalid_argument 7 refused   8 unsupported
  Every response also carries a stable "code" field matching these names.

EVENTS (kd poll-event pops one, non-blocking, "" when empty):
  The queue holds 64 events and drops the oldest when full, so a slow poller
  loses events. Do not use it as the only signal that something finished;
  poll transfer-status or wait-connected instead. Events are opaque strings,
  some in a "prefix:value" shape, e.g. connect_status:..., tokens_added.

ENVIRONMENT (for "kd start"). A switch is on for any value but 0, false, no and off:
  KD_RELAY                Relay URL        (default: https://keibidroprelay.keibisoft.com)
  KD_INBOUND_PORT         Listen port      (default: 26441)
  KD_OUTBOUND_PORT        Outbound port    (default: 26442)
                          The app uses 26431 and 26432. A port set in
                          config.toml or here is used as given.
  KD_SAVE_PATH            Where to save received files
  KD_MOUNT_PATH           FUSE mount point (default on Windows: drive T:, or
                          the next free drive when T: is in use)
  KD_NO_FUSE              1: no Teleport folder, files are copied instead
  KD_LOG_FILE             Log file path    (default: stderr)
  KD_INCOGNITO            1: a temporary code, no identity saved
  KD_PASSPHRASE_PROTECT   1: ask for a passphrase that encrypts the identity
                          Do not set this headless: it reads from a TTY.
  KD_SOCKET               Unix socket path (default: a folder only you can open:
                          $XDG_RUNTIME_DIR/keibidrop/kd.sock or $TMPDIR/keibidrop-<uid>/kd.sock
                          on Linux, $TMPDIR/kd.sock on macOS, %TEMP%\kd.sock on Windows)
  KEIBIDROP_CONFIG_DIR    Config and identity directory. Set a distinct one per
                          daemon: two daemons sharing it load the same identity
                          and get identical fingerprints, which connect rejects.

TUNING (for "kd start"). The defaults suit most people: change one only for a
reason you know. The config file (kd config-path) explains every setting.
  KD_STRICT=1                       Never use the relay. The same speed when a direct
                                    path works; without one, connect fails. Default: off.
  KEIBIDROP_READ_AHEAD_WINDOW_MB=N  Fetch up to N MB ahead while a file is read in
                                    order. Higher: smoother far playback, and data that
                                    may never be read. 0: video over a long link
                                    pauses. 0 to 1024. Default: 64.
  KEIBIDROP_PREFETCH_AUTO_MB=N      Fetch all of each opened file of N MB or more, in
                                    the background. 0: only what is read. Default: 0.
  KEIBIDROP_PREFETCH_ON_OPEN=1      Fetch every opened file in full. The most data:
                                    programs open files to preview them. Default: off.
  KEIBIDROP_LIVE_COLLAB=1           macOS: check a file's time at each open (macFUSE
                                    auto_cache). Not needed to see the peer's changes.
                                    Default: off.
  KD_SCAN_SHARED_ON_START=1         Offer every file already in the save folder when a
                                    session starts (names only until read). Default: off.
  KD_RESCAN_SHARED_SECONDS=N        With that on, look for new files every N seconds:
                                    a walk of the folder; only new files go out. 0 off,
                                    else 5 to 86400. Default: 30.
  KD_SHARE_READ_ONLY=1              Refuse every change the peer sends. Default: off.
  KD_MOUNT_READ_ONLY=1              Programs here can read the mount, not change it.
  KD_PRESERVE_METADATA=1            Saved files keep the origin's times and permissions.

EXAMPLE (first connection):
  KD_SAVE_PATH=./received KD_NO_FUSE=1 kd start
  kd show fingerprint              # send this to your peer
  kd register <peer-fingerprint>   # paste theirs
  kd connect                       # both peers run this
  kd add ./myfile.pdf              # share a file
  kd list                          # see remote files
  kd pull somefile.txt ./local.txt # download
  kd save-contact Alice            # save peer for next time
  kd disconnect
  kd stop

EXAMPLE (reconnect with saved contact):
  KD_SAVE_PATH=./received KD_NO_FUSE=1 kd start
  kd contacts                      # list saved contacts
  kd quick-connect <fingerprint>   # 1-click, no code exchange
  kd list
  kd disconnect
  kd stop

All output is JSON: {"ok":true,"data":{...}} or {"ok":false,"error":"..."}
Use "kd status" after connecting to see share_path (the peer's files), mount_path, save_path, and peer info.

` + sourceLine

	fmt.Println(help)
}

func main() {
	if len(os.Args) < 2 {
		printHelp()
		os.Exit(0)
	}

	cmd := os.Args[1]
	switch cmd {
	case "start":
		runDaemon()
	case "feedback":
		runFeedback(os.Args[2:])
	case "update-check":
		// Needs no daemon: one request to keibidrop.com, or the day's answer.
		resp := cmdUpdateCheck(os.Args[2:])
		b, _ := json.Marshal(resp)
		fmt.Println(string(b))
		if !resp.OK {
			os.Exit(exitCodeFor(resp.Code))
		}
	case "mcpfs":
		// A folder on this machine needs no daemon. Sharing asks it one thing:
		// where the Teleport folder is.
		os.Exit(runMcpfs(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	case "help", "--help", "-h":
		printHelp()
	case "--version", "-v":
		runVersionFlag()
	default:
		runClient(cmd, os.Args[2:])
	}
}

// sourceLine ends kd's help and its --version answer: the one place a person
// can read the source and leave a star. JSON answers never carry it.
const sourceLine = "Source and stars: https://github.com/KeibiSoft/KeibiDrop"

// runVersionFlag answers `kd --version`: an install check runs it before any
// daemon exists, so the version JSON comes first, the source line last.
func runVersionFlag() {
	printVersion(false)
	fmt.Println(sourceLine)
}

// printVersion answers with this binary's version and no daemon. The "daemon"
// field tells a script which of the two versions it is reading.
func printVersion(daemonDown bool) {
	data := map[string]string{"version": common.Version, "commit": common.CommitHash}
	if daemonDown {
		data["daemon"] = "not running"
	}
	b, _ := json.Marshal(okResponse(data))
	fmt.Println(string(b))
}

// cmdUpdateCheck asks keibidrop.com for the newest release once a day (cached
// in the config folder), or now with --force, and answers config.UpdateInfo. It
// needs no daemon and ignores update_check: the person asked.
func cmdUpdateCheck(args []string) Response {
	force := false
	for _, a := range args {
		switch a {
		case "--force", "-f":
			force = true
		default:
			return errResponse("usage: kd update-check [--force]")
		}
	}
	info, err := config.CheckUpdateCached(context.Background(), common.Version, force)
	if err != nil {
		return errResponse("update check: " + err.Error())
	}
	return okResponse(info)
}

// runFeedback needs no daemon: it posts straight to the endpoint.
func runFeedback(args []string) {
	stars, rest := feedbackStars(args)
	msg := strings.TrimSpace(strings.Join(rest, " "))
	if msg == "" && stars == 0 {
		fmt.Println("Usage: kd feedback [--stars 1-5] [any words]")
		fmt.Println("A rating alone is fine, a few words are fine, both are fine.")
		fmt.Println("Include an email address if you want a reply.")
		os.Exit(1)
	}
	err := feedback.Send(feedback.Report{
		Message: msg,
		Version: common.Version,
		Surface: "kd",
		Rating:  stars,
	})
	if err != nil {
		fmt.Println("Could not send:", err)
		fmt.Println("You can email marius@keibisoft.com instead.")
		os.Exit(1)
	}
	fmt.Println("Sent. Thanks.")
}

// feedbackStars takes --stars N, -s N or --stars=N out of args. Anything
// that is not 1 to 5 counts as no rating.
func feedbackStars(args []string) (int, []string) {
	stars := 0
	rest := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		val := ""
		switch {
		case strings.HasPrefix(a, "--stars="):
			val = strings.TrimPrefix(a, "--stars=")
		case (a == "--stars" || a == "-s") && i+1 < len(args):
			i++
			val = args[i]
		default:
			rest = append(rest, a)
			continue
		}
		if n, err := strconv.Atoi(strings.TrimSpace(val)); err == nil && n >= 1 && n <= 5 {
			stars = n
		}
	}
	return stars, rest
}

// daemonCtx is the daemon's root context, so a request handler can arm the
// auto-connect watchdog for the rest of the process.
var daemonCtx context.Context

// armAutoConnect makes a freshly saved contact the connect-on-start peer when
// none is set yet, so a laptop that paired with an always-on box comes back on
// its own after the box restarts (BUGS 10). An existing choice is kept; the
// return value names the armed peer either way.
func armAutoConnect(kd *common.KeibiDrop, name string) (string, error) {
	cfg, err := config.Load()
	if err != nil {
		return "", err
	}
	if cfg.AutoConnectPeer != "" {
		return cfg.AutoConnectPeer, nil
	}
	// Never save a peer that resolves to no contact: the next start could
	// not arm it, and it would block every later choice (seen 2026-12-13).
	if _, err := kd.ResolveContact(name); err != nil {
		return "", err
	}
	if err := config.Update(func(c *config.Config) error { c.AutoConnectPeer = name; return nil }); err != nil {
		return "", err
	}
	kd.AutoConnectPeer = name
	if daemonCtx != nil && !kd.AutoConnectArmed() {
		if err := kd.StartAutoConnect(daemonCtx); err != nil {
			return name, err
		}
	}
	return name, nil
}

// daemonCtxOrBackground is the daemon's root context, or Background in a test
// that built no daemon.
func daemonCtxOrBackground() context.Context {
	if daemonCtx != nil {
		return daemonCtx
	}
	return context.Background()
}

// inviteFlags reads the invite verb's flags: --link, --qr (the same secret)
// or --code pick the form, --mine the trust. It returns "" for the form when
// no flag was given, so the verb keeps its old answer.
func inviteFlags(args []string) (form, trust string, rest []string) {
	for _, a := range args {
		switch a {
		case "--link", "--qr":
			form = common.InviteFormLink
		case "--code":
			form = common.InviteFormCode
		case "--mine":
			trust = identity.TrustMine
		case "--friend":
			trust = identity.TrustFriend
		default:
			rest = append(rest, a)
		}
	}
	return form, trust, rest
}

// mineFlag pulls --mine out of the join verb's args: the person says the
// inviter is a device of theirs. The invite alone never decides that.
func mineFlag(args []string) (own bool, rest []string) {
	for _, a := range args {
		if a == "--mine" {
			own = true
			continue
		}
		rest = append(rest, a)
	}
	return own, rest
}

// noteFlag pulls --note <text> or --note=<text> out of the send verb's args.
func noteFlag(args []string) (rest []string, note string) {
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--note" && i+1 < len(args):
			note = args[i+1]
			i++
		case strings.HasPrefix(args[i], "--note="):
			note = strings.TrimPrefix(args[i], "--note=")
		default:
			rest = append(rest, args[i])
		}
	}
	return rest, note
}

// cmdJoinInvite opens an invite (a link, a QR's link, a typed code, or a full
// code) and connects: the card is printed with the answer, since a CLI has
// nobody to show it to first.
func cmdJoinInvite(kd *common.KeibiDrop, req Request) Response {
	own, rest := mineFlag(req.Args)
	offer, err := kd.InviteJoin(strings.Join(rest, ""))
	if err != nil {
		return errResponse(err.Error())
	}
	if offer.FullCode {
		// The old two-sided flow: the other side registers this code too.
		resp := cmdConnectBounded(kd, req)
		return withOffer(resp, offer)
	}
	if kd.OpInProgress.Add(1) != 1 {
		kd.OpInProgress.Add(-1)
		return errCoded(codeBusy, "a connect is already in progress")
	}
	savedAs := identity.TrustFriend
	if own {
		savedAs = identity.TrustMine
	}
	errCh := make(chan error, 1)
	go func() {
		err := kd.AcceptInvite(offer.Fingerprint, own)
		kd.OpInProgress.Add(-1)
		if err == nil {
			// Also when the caller stopped waiting: the connect went on.
			_ = armIfOwnDevice(kd, offer.Fingerprint, savedAs)
		}
		errCh <- err
	}()
	timer := time.NewTimer(timeoutOrDefault(req, defaultConnectTimeout))
	defer timer.Stop()
	select {
	case err := <-errCh:
		if err != nil {
			return withOffer(errResponseFor(err), offer)
		}
		return withOffer(okResponse(map[string]string{"status": "connected", "peer_ip": kd.PeerIPv6IP, "saved_as": savedAs}), offer)
	case <-timer.C:
		return withOffer(errCoded(codeTimeout, "not connected in time; the connect goes on, use wait-connected"), offer)
	}
}

// cmdConnectBounded is connect with the request's timeout when it has one.
func cmdConnectBounded(kd *common.KeibiDrop, req Request) Response {
	if req.TimeoutS > 0 {
		return runBoundedConnect(kd, timeoutOrDefault(req, defaultConnectTimeout), kd.Connect)
	}
	return cmdConnect(kd)
}

// withOffer adds the invite card to a response, so the caller sees who it
// connected to, or failed to.
func withOffer(resp Response, offer *common.InviteOffer) Response {
	var data map[string]any
	if len(resp.Data) > 0 {
		_ = json.Unmarshal(resp.Data, &data)
	}
	if data == nil {
		data = map[string]any{}
	}
	data["peer"] = offer
	resp.Data = mustMarshal(data)
	return resp
}

// shareOf is the share folder for a configured mount path: where the peer's
// files will be readable once FUSE mounts. "" with FUSE off.
func shareOf(isFuse bool, mountPath string) string {
	if !isFuse {
		return ""
	}
	return filesystem.SharePath(mountPath)
}
