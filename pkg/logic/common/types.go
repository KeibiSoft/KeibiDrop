// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

package common

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/KeibiSoft/KeibiDrop/pkg/codec"
	"github.com/KeibiSoft/KeibiDrop/pkg/config"
	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
	"github.com/KeibiSoft/KeibiDrop/pkg/logic/service"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	synctracker "github.com/KeibiSoft/KeibiDrop/pkg/sync-tracker"
	"github.com/KeibiSoft/KeibiDrop/pkg/transport"
	"google.golang.org/grpc"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
)

type KeibiDrop struct {
	logger       *slog.Logger
	relayClient  *http.Client
	RelayEndoint *url.URL

	Identity       *identity.DeviceIdentity
	AddressBook    *identity.AddressBook
	Incognito      bool
	identityOpts   EnableOpts
	identityConfig string
	identitySrc    identity.MasterKeySource // what the identity was loaded with; SetName saves through it

	// DeviceKind is the kind the surface declares when the identity has none.
	// Usage, the wizard's answer, sets a new contact's trust. Inbox receives a
	// friend's send. The peer hint precedes any handshake. Under mu.
	DeviceKind   string
	Usage        string
	Inbox        string
	peerHintName string
	peerHintKind string
	// firstContact is the code of a device both people accepted in this
	// connect's local pairing, saved as a contact once the session is up
	// (saveFirstContact); under mu.
	firstContact string
	// RTCOff and STUN carry the config's rtc and stun keys for the WebRTC lane,
	// which reads them beside KD_RTC and KD_STUN.
	RTCOff bool
	STUN   string
	// requests holds the requests waiting for a person's answer, by device
	// code; invites the invites this device made or joined, by relay id; offer
	// the peer's transfer offer. All under mu.
	requests         map[string]*pendingRequest
	requestNoted     map[string]time.Time // last connect_request event per device; under mu
	strangerCards    map[string]time.Time // strangers that got a card in the last minute; under mu
	invites          map[string]*inviteState
	invitesFileMu    sync.Mutex // serializes the invites file; taken before mu, never inside it
	offer            *TransferOffer
	answerBy         *answerDeadline // the time a send gives its friend to arrive (send.go); under mu
	offerPreAccepted map[string]bool // sends the person accepted at the knock, by code
	knockPolls       atomic.Uint64
	// calls are the connects that wait for a contact's answer; knockCarried
	// counts the knock polls in flight per code (busy.go); invitePolls are the
	// polls for invite answers (invite.go). Under mu.
	calls           map[string]*outCall
	knockCarried    map[string]int
	invitePolls     map[string]*invitePoll
	invitePollEnded chan struct{}
	// presenceCache holds the last batched /presence answer per contact and
	// when it was read; CheckContactPresence serves from it while fresh.
	presenceCache   map[string]bool
	presenceCacheAt time.Time
	// lanListening marks a ListenLAN in progress; lanListenDone closes when
	// it returns. Under mu.
	lanListening  bool
	lanListenDone chan struct{}
	// lanListenDisplaced marks a ListenLAN that another connect ended: the
	// TOFU marker it leaves belongs to that connect now.
	lanListenDisplaced atomic.Bool
	// presenceArmed marks the one presence heartbeat loop of the process.
	presenceArmed atomic.Bool

	IsFUSE         bool
	IsLocalMode    bool
	BridgeAddr     string   // TCP bridge relay address for firewall traversal
	StrictMode     bool     // Disables the data relay fallback: direct connections only.
	ConnectionMode ConnMode // Set after a successful connection (conn_mode.go).
	OpInProgress   atomic.Int32

	bridgeBase     string      // Bridge address as configured at room entry, the dial failover target.
	bridgeFellBack atomic.Bool // A bridge dial failed over to bridgeBase; sticky so every lane and reconnect agrees.
	bridgeWalk     bridgeWalk  // The relay's bridge list for this connect and the entry the next dial takes; under mu (bridge.go).

	// Prepaid relay tokens (tokens.go).
	wallet      *TokenWallet
	walletOnce  sync.Once
	tokenSess   *tokenSession // one per room session, under mu; nil when unfunded
	busyFlag    bool          // relay flagged the assigned bridge busy; under mu
	busyNotice  string        // server-supplied user-facing text; under mu
	busyEventAt atomic.Int64  // unix time of the last relay_busy event (throttle)

	creditLowNoted  atomic.Bool // latched after the 50 GB warning fires
	creditCritNoted atomic.Bool // latched after the 2 GB warning fires
	buyClaims       []buyClaim  // purchases opened and not yet landed, oldest first; under mu
	buyPolling      bool        // claimPollLoop is running; under mu

	// Surface names this client in the purchase claims it opens ("desktop",
	// "kd", "cli", "mcp"), so a sale says where it was made. Set once, before
	// the first purchase.
	Surface string

	session *session.Session

	PeerIPv6IP     string
	PeerIPv4IP     string   // The peer's public IPv4 from its registration; "" when it has none.
	PeerLocalAddrs []string // LAN IPs from the relay registration, for same-network direct connect.

	LocalIPv6IP string
	inboundPort int
	listener    net.Listener // Guarded by kd.mu.

	// Filesystem.
	FS             *filesystem.FS
	KDSvc          *service.KeibidropServiceImpl
	KDClient       bindings.KeibiServiceClient
	grpcClientConn *grpc.ClientConn

	// A friend that restarts during a session (friend_restart.go): this
	// instance's per-start id for the handshake, the friend's last id, and what
	// the Teleport folder announced in this session.
	bootID       string
	friendBoot   friendBootState
	teleportSent teleportAnnounces
	// The Teleport files offered to each friend, kept across sessions with a
	// persistent identity (teleport_offers.go).
	teleportStore  *teleportOffersStore
	teleportOffers teleportOffers
	// lastFriend is the fingerprint of the friend of the last session (a
	// string): changes made while no session runs are kept for it.
	lastFriend atomic.Value

	// QUIC control channel: a UDP gRPC pair that mirrors the TCP pair for control,
	// metadata, and IP-change survival. File transfer stays on TCP. It comes up when the
	// peer negotiated QUIC keys, and any failure leaves the session TCP-only.
	quicControlClient   *grpc.ClientConn
	quicControlServer   *grpc.Server
	quicControlLn       net.Listener              // Generation marker: serveQUICControl only attaches to the current one.
	quicControlMig      *transport.MigratableConn // Migration handle: MigrateQUICControl moves the path, and gRPC never notices.
	quicControlSC       *session.SecureConn       // Dial-side conn: epoch observability for QUICWriterEpoch.
	quicDialSC          *session.SecureConn       // Dial-side conn still verifying. In the fold set. Guarded by kd.mu.
	quicPeerAddr        string                    // Peer's UDP control endpoint, kept for the self-heal redial.
	quicRedialing       atomic.Bool               // Single-flight guard: at most one background redial.
	quicArming          atomic.Bool               // Single-flight guard for the arming loop that waits out a stale maintainer.
	connectAborted      atomic.Bool               // Set by NotifyDisconnect so a create still waiting for its peer stops.
	quicHBCancel        context.CancelFunc        // Cancels the current generation's control heartbeat. Guarded by kd.mu.
	disconnectDeferrals atomic.Int32              // Bounded count of disconnects deferred for active transfers.
	quicMetaSent        atomic.Uint64             // Metadata RPCs that rode the QUIC channel. For diagnostics and tests.
	quicGen             atomic.Uint64             // Channel generation. Every lane log line carries it, so two cycles never read as one.
	quicAccepted        atomic.Uint64             // Inbound QUIC control conns accepted. The half-lane that was invisible before.
	quicLastDialErr     string                    // Reason the outbound lane is down, for kd status. Guarded by kd.mu.
	quicClientGen       uint64                    // Generation of quicControlClient. Guarded by kd.mu.
	quicServerFull      bool                      // The QUIC server carries KeibiService, not Ping alone. Guarded by kd.mu.
	quicRetired         []*retiredLane            // Clients a newer lane replaced, open for their grace. Guarded by kd.mu.
	quicPingOK          atomic.Int64              // Unix ns of the QUIC lane's last answered Ping.

	// Non-FUSE fallback.
	SyncTracker *synctracker.SyncTracker

	// shareTracker is the live connection's SyncTracker, published when the
	// server stack is built, so watchSharedFiles never reads the field Run
	// replaces.
	shareTracker atomic.Pointer[synctracker.SyncTracker]
	// shareKick carries the shared files that AddFile announced or the friend
	// opened, so the watcher checks them before its next tick.
	shareKick chan shareKickMsg

	// Paths for the virtual mount point and the save folder.
	ToMount string
	ToSave  string

	// Collab sync options.
	PrefetchOnOpen bool
	PushOnWrite    bool
	// AutoCache enables the macFUSE auto_cache mount option, so a peer's same-size
	// in-place edit shows live. The caller sets it from config.LiveCollab. False = git-safe.
	AutoCache           bool
	PrefetchAutoMB      int    // Files >= this many MB auto-prefetch on open. From config.PrefetchAutoMB. 0 = off.
	ReadAheadWindowMB   int    // Cap in MB for predictive sequential read-ahead. From config.ReadAheadWindowMB. 0 = off.
	ScanSharedOnStart   bool   // Announce files already in ToSave when a session starts. From config.ScanSharedOnStart.
	RescanSharedSeconds int    // Re-walk ToSave this often while a session runs and announce new files. From config.RescanSharedSeconds. 0 = off.
	AutoConnectPeer     string // Saved contact to connect to on startup, with retry. From config.AutoConnectPeer.
	ShareReadOnly       bool   // Refuse every inbound peer mutation at the service layer. From config.ShareReadOnly.
	MountReadOnly       bool   // Local FUSE mount returns EROFS on write ops. From config.MountReadOnly.
	PreserveMetadata    bool   // Apply the origin's mode and times to files saved on disk. From config.PreserveMetadata.
	// rescanGen retires an older rescan loop when a reconnect starts a new one.
	rescanGen atomic.Uint64
	// peerSaidGoodbye records that no reconnect is left to defer to: the peer
	// said goodbye, or the reconnect manager gave up. No reconnect runs after
	// one, so the auto-connect loop redials without the rearm grace.
	peerSaidGoodbye atomic.Bool
	// peerLeaving: this session's friend said goodbye, so a closed inbound
	// leg is its leaving, not a link to rebuild. Reset at each session start.
	peerLeaving      atomic.Bool
	laneGen          atomic.Uint64 // bumped when a lane comes up or goes down; open pools follow it
	autoConnectArmed atomic.Bool   // StartAutoConnect started its loop; a give-up then ends the session so the loop redials.
	// autoConnectPaused parks the watchdog after a person cancelled its dial,
	// until a session exists again. PauseAutoConnect sets it.
	autoConnectPaused atomic.Bool
	// autoConnectTarget is the contact fingerprint the armed loop dials, read
	// by peerKnownAbsent. Nil until StartAutoConnect resolves one.
	autoConnectTarget atomic.Pointer[string]
	// presenceSeen records, per contact fingerprint, the unix time the relay
	// last reported that contact online. The bridge-leg gate needs it: a
	// contact never seen present is one whose build or address book we know
	// nothing about, and it must keep the old behaviour. Written by
	// contactPresent, read by shouldParkBridgeLeg.
	presenceSeen sync.Map // string -> int64 unix seconds
	// presenceReliable holds the contacts whose last handshake here declared a
	// cipher (0.4.9 and newer). Older desktop builds stop posting presence after
	// a disconnect, so the gate reads absence only for these. Written by
	// finishConnect, read by shouldParkBridgeLeg.
	presenceReliable sync.Map // string -> bool
	// bridgeSkippedRounds counts rounds that opened no bridge leg because the
	// contact was absent, and bridgeLegsDiedTwice counts rounds where the
	// bridge expired both legs before any joiner spoke. Both ride the round's
	// own log line every fourth round, so a NAS that looks idle can be told
	// apart from one that is stuck, without a new status field in four
	// frontends.
	bridgeSkippedRounds atomic.Uint64
	bridgeLegsDiedTwice atomic.Uint64
	// connectCancelled makes a pending CreateRoom or JoinRoom wait return, so a
	// disconnect frees the daemon instead of holding it until Timeout.
	connectCancelled atomic.Bool
	// connectInFlight is held by the one CreateRoom or JoinRoom that runs, from
	// whichever frontend or the auto-connect loop. beginConnect owns it.
	connectInFlight atomic.Bool
	// inflight is the connect that holds connectInFlight: its peer, the abort
	// context a cancel ends its long waits through (NotifyDisconnect and
	// CancelPendingConnect cancel it), and its result for callers that joined
	// it. Under mu; nil between connects.
	inflight *inflightConnect
	// activeFetches counts on-demand block fetches in flight. A 16 MiB block on
	// a slow link holds the wire for seconds and can starve a heartbeat, so a
	// failed heartbeat during one is deferred like one during a pull.
	activeFetches atomic.Int64
	// connectStatus is the last connect_status text emitted while a create or
	// join waits for the peer. SessionState shows it; the wait clears it.
	connectStatus atomic.Value
	// relayThrottled marks a session whose free relay lane held a reader for
	// seconds; relaySlowSignalled latches the one reminder per session.
	relayThrottled     atomic.Bool
	relaySlowSignalled atomic.Bool
	// diskLow mirrors the filesystem's free-space guard for the state line.
	diskLow atomic.Bool
	// clockSkew is this clock minus the friend's in nanoseconds, from the
	// health monitor. clockSkewKnown is false until the session measured it.
	// clockSkewReported is the value that the last clock_skew event carried.
	clockSkew         atomic.Int64
	clockSkewKnown    atomic.Bool
	clockSkewMu       sync.Mutex
	clockSkewReported time.Duration // under clockSkewMu
	// mountFailed holds why the folder could not be remounted (a string), or
	// "" while it is mounted or a remount is still due. mountLoop sets it.
	mountFailed atomic.Value
	// Throughput over the last sample interval, fed by throughput().
	tpMu                   sync.Mutex
	tpAt                   time.Time
	tpSent, tpRecv         uint64
	tpRateSent, tpRateRecv uint64
	tpHist                 []tpSample // the samples of the last 2*tpWindow, oldest first (the tray's mean)

	// Signals for loop management.
	signals      chan TaskSignal
	running      atomic.Bool
	stopDone     chan struct{} // Closed when the Stop handler completes.
	ctx          context.Context
	Cancel       context.CancelFunc // The session cancel: Stop calls it on every disconnect. Never store a process cancel here; the 0.4.8 desktop app did, and its first disconnect ended every loop on that context. cancelContext reports it when it happens.
	parentCtx    context.Context    // The context the frontend built the engine from, kept to report that mistake.
	shutdown     chan struct{}      // Shutdown closes it to exit Run permanently.
	shutdownOnce sync.Once
	runExited    chan struct{} // Run closes it when it returns for good: FUSE unmounted, listener closed.
	mu           sync.Mutex

	refreshSession func() *session.Session

	// gRPC server and readiness signals.
	grpcServer          *grpc.Server
	filesystemReady     chan struct{}
	filesystemReadyOnce sync.Once
	serverReadyMu       sync.Mutex

	// Event callback. The FFI layer wires it to push events to the UI.
	OnEvent func(string)

	// OnPeerVerified fires with the peer's verified fingerprint when the handshake
	// confirms identity, before any files sync. setupFilesystem wires it to scope the
	// FUSE cache to the peer: drop another peer's view, keep the same peer's.
	OnPeerVerified func(fp string)

	// Connection resilience.
	HealthMonitor    *session.HealthMonitor
	ReconnectManager *session.ReconnectManager
	RelayKeepalive   *RelayKeepalive
	netWatchCancel   context.CancelFunc // stops the network watcher (netwatch.go)

	// Notification queue: a bounded channel, so large clones do not spawn 600+
	// goroutines. A single worker drains and sends sequentially.
	notifyCh chan *bindings.NotifyRequest

	// pendingNotifies counts REMOVE/RENAME/ADD_DIR notifies queued or in flight. The
	// worker has no retry queue, and only ADD_FILE replays, so a socket drop here would
	// lose the delete or rename. onRekeyNeeded defers while it is > 0.
	pendingNotifies atomic.Int64

	// wireBase folds the totals of retired sessions and demoted QUIC lanes,
	// so WireStatsTotal survives session rebuilds and lane changes.
	wireBaseSent atomic.Uint64
	wireBaseRecv atomic.Uint64

	// peerRefusedWrites counts local changes the peer refused because its share
	// is read-only. Those bytes stay local and shadow the origin in the mount.
	peerRefusedWrites atomic.Uint64

	// tearingDown gates the reconnect goroutine: Run's teardown sets it first, so
	// onReconnected stops instead of rebuilding the stack that teardown nils.
	tearingDown atomic.Bool

	// eagerFoldInFlight is the single-flight guard for the eager entropy fold: at most
	// one round at a time. The round clears it on finish. A reconnect re-folds on the
	// fresh session key.
	eagerFoldInFlight atomic.Bool

	// eagerFoldRearm: a trigger during an in-flight round runs one follow-up instead of dropping.
	eagerFoldRearm atomic.Bool

	// eagerFoldScheduled is the coalescing latch for lane-wire arrival triggers.
	eagerFoldScheduled atomic.Bool

	// Reachability hints. inboundBlocked means nothing reaches the local listener. It
	// rides the encrypted registration, so the peer skips a doomed dial.
	// peerInboundBlocked is the same flag from the peer. *On/*At scope the verdict, so
	// it expires instead of pinning the node to the relay.
	inboundBlocked     atomic.Bool
	peerInboundBlocked atomic.Bool
	// peerMixedLegs is the creator's MixedLegs capability from its registration.
	peerMixedLegs atomic.Bool
	// connectMode is the mode the session was made with. The reconnect order follows
	// it, so a session that fell back to the bridge retries its shape next outage.
	connectMode      ConnMode
	inboundBlockedOn atomic.Value // string
	probedOn         atomic.Value // string: the local address the relay probe last ran on
	probedAt         atomic.Int64 // Unix nano of that probe, so the verdict expires.
	probedReachable  atomic.Bool  // The relay reached the listener on that probe.
	// publicIPv4 is the address the relay dialed back on the last probe that went
	// over IPv4, with its verdict. A NAS with a forwarded port and no IPv6 route
	// is reached through it (dial_addrs.go).
	publicIPv4          atomic.Value // string
	inbound4Reachable   atomic.Bool
	peerInbound4Blocked atomic.Bool                  // The peer's IPv4 hint says nothing reaches it.
	peerDialedIP        atomic.Value                 // string: the peer address that answered the direct dial.
	parkedBridgeIn      net.Conn                     // Creator's bridge inbound leg kept open between rounds; see bridgeInbound.
	rtcLeg              *rtcLegHolder                // Creator's WebRTC leg state across the rounds of one create; see rtc_leg.go.
	rtcCursors          map[string]uint64            // Per peer, the newest rtc queue seq read, kept across creates; under mu. See rtc_leg.go.
	rtcLane             atomic.Bool                  // The session runs on WebRTC data channels (a browser friend, 0.6.0).
	codecPolicy         atomic.Pointer[codec.Policy] // What the handlers may pack for the peer; see codec_policy.go.

	// Active downloads registry for pause/cancel support.
	activeDownloads   map[string]context.CancelFunc
	activeBitmaps     map[string]*filesystem.ChunkBitmap
	activeSidecars    map[string]string   // Remote name to the running pull's .kdbitmap path; CancelDownload marks it paused.
	pulling           map[string]struct{} // Local files with a pull running; see claimPull.
	activeDownloadsMu sync.Mutex

	// Download registry: maps bitmaps to their peer with HMAC tags, not fingerprints.
	dlRegistry  *downloadRegistry
	completed   *completedStore // Downloads this install finished; SaveFile trusts only these.
	registryKey []byte

	// Preserved shared files from the previous session. Served only to the same peer.
	lastSharedPeerFP string
	lastSharedFiles  map[string]*synctracker.File
	sharedStore      *sharedFilesStore
}

type TaskSignal int

const (
	Start TaskSignal = iota
	Stop
)

// NewKeibiDrop builds a KeibiDrop and probes the local global IPv6 address.
func NewKeibiDrop(ctx context.Context, logger *slog.Logger, isFuse bool, relayURL *url.URL, inboundPort int, defaultOutboundPort int, toMount string, toSave string, prefetchOnOpen bool, pushOnWrite bool) (*KeibiDrop, error) {
	ipv6, err := GetGlobalIPv6()
	if err != nil {
		// Non-fatal: Android restricts net.Interfaces(). Mobile peers use the
		// outbound-only bridge relay, so a local IPv6 is not required.
		logger.Warn("Failed to get local IPv6 (non-fatal on mobile)", "error", err)
		ipv6 = ""
	}

	return NewKeibiDropWithIP(ctx, logger, isFuse, relayURL, inboundPort, defaultOutboundPort, toMount, toSave, prefetchOnOpen, pushOnWrite, ipv6)
}

// NewKeibiDropWithIP is NewKeibiDrop with an explicit IPv6 address instead of a
// network probe. It enables tests on machines without a global IPv6 address.
func NewKeibiDropWithIP(ctx context.Context, logger *slog.Logger, isFuse bool, relayURL *url.URL, inboundPort int, defaultOutboundPort int, toMount string, toSave string, prefetchOnOpen bool, pushOnWrite bool, ipv6Address string) (*KeibiDrop, error) {
	// A peer dials a listen port only in the peer range and the relay probes only
	// that range, so a listener outside it is never reached and every session went
	// to the bridge with no error (BUGS 34). Port 0, any free port, is for tests.
	if inboundPort != 0 && !config.ValidPeerPort(inboundPort) {
		return nil, fmt.Errorf("inbound port %d is outside %d-%d, the only ports peers dial",
			inboundPort, config.MinPeerPort, config.MaxPeerPort)
	}

	client := &http.Client{
		Timeout: 10 * time.Second,
	}

	refreshSession := func() *session.Session {
		session, err := session.InitSession(logger, defaultOutboundPort, inboundPort)
		if err != nil {
			logger.Error("Failed to init session", "error", err)
			return nil
		}

		return session
	}

	session, err := session.InitSession(logger, defaultOutboundPort, inboundPort)
	if err != nil {
		logger.Error("Failed to init session", "error", err)
		return nil, err
	}

	addr := net.JoinHostPort("", strconv.Itoa(inboundPort))
	listener, err := listenInbound("tcp", addr)
	if err != nil {
		return nil, err
	}

	// On Windows a drive mount point (the default T:) that is in use moves to
	// the next free drive, here at the start: everything after reads ToMount.
	if free := filesystem.FreeMountPoint(runtime.GOOS, toMount); free != toMount {
		logger.Warn("Drive in use, the mount takes the next free drive", "configured", toMount, "mount", free)
		toMount = free
	}

	// Wrap the incoming context, so Cancel is always available for disconnect handling.
	parent := ctx
	ctx, cancel := context.WithCancel(ctx)

	kd := &KeibiDrop{
		logger:       logger,
		IsFUSE:       isFuse,
		relayClient:  client,
		RelayEndoint: relayURL,
		session:      session,
		LocalIPv6IP:  ipv6Address,
		inboundPort:  inboundPort,
		listener:     listener,
		signals:      make(chan TaskSignal, 2),
		// running stays false until Start.
		ctx:             ctx,
		Cancel:          cancel,
		parentCtx:       parent,
		shutdown:        make(chan struct{}),
		runExited:       make(chan struct{}),
		mu:              sync.Mutex{},
		refreshSession:  refreshSession,
		ToMount:         toMount,
		ToSave:          toSave,
		PrefetchOnOpen:  prefetchOnOpen,
		PushOnWrite:     pushOnWrite,
		filesystemReady: make(chan struct{}),
		serverReadyMu:   sync.Mutex{},
		SyncTracker:     synctracker.NewSyncTracker(),
		shareKick:       make(chan shareKickMsg, 64),
		activeDownloads: make(map[string]context.CancelFunc),
		activeBitmaps:   make(map[string]*filesystem.ChunkBitmap),
		dlRegistry:      newDownloadRegistry("", nil),
		completed:       newCompletedStore("", nil),
		Inbox:           config.DefaultInboxPath(),
		bootID:          newBootID(),
	}
	kd.stampSession(session)

	return kd, nil
}

// EnableOpts controls how persistent identity loads:
//   - PassphraseProtect: opt into Tier 2, a passphrase-derived key.
//     Requires a non-nil PassphraseProvider.
//   - PassphraseProvider: runs once when PassphraseProtect is true to obtain the
//     passphrase. Typical sources: TTY prompt, stdin bridge, test stub.
type EnableOpts struct {
	PassphraseProtect  bool
	PassphraseProvider func() (string, error)
	ExternalMaster     []byte // 32-byte key from mobile bridge (iOS Keychain / Android Keystore)
}

// EnablePersistentIdentity replaces ephemeral keys with a stable device identity.
// Call it before CreateRoom/JoinRoom. It loads or creates the identity in configDir,
// rebuilds the session with stable keys, and loads the address book.
func (kd *KeibiDrop) EnablePersistentIdentity(configDir string, opts EnableOpts) error {
	logger := kd.logger.With("method", "enable-persistent-identity", "configDir", configDir, "passphrase", opts.PassphraseProtect)
	logger.Info("Starting")

	src, err := identity.NewMasterKeySource(identity.KeySourceOpts{
		ConfigDir:          configDir,
		PassphraseProtect:  opts.PassphraseProtect,
		PassphraseProvider: opts.PassphraseProvider,
		ExternalMaster:     opts.ExternalMaster,
		Logger:             kd.logger,
	})
	if err != nil {
		return fmt.Errorf("init key source: %w", err)
	}

	logger.Info("Key source tier selected", "tier", src.Tier())

	id, err := identity.LoadOrCreate(configDir, src)
	if err != nil {
		return fmt.Errorf("load identity: %w", err)
	}

	ab, err := identity.LoadAddressBook(configDir, src)
	if err != nil {
		return fmt.Errorf("load address book: %w", err)
	}

	outPort := kd.session.DefaultOutboundPort
	inPort := kd.session.DefaultInboundPort
	sess, err := session.InitSessionWithKeys(kd.logger, id.Keys, outPort, inPort)
	if err != nil {
		return fmt.Errorf("init session with keys: %w", err)
	}

	kd.Identity = id
	kd.AddressBook = ab
	kd.identitySrc = src
	sess.ExtraFoldConns = kd.quicFoldConns // Fold rounds cover the QUIC lane too.
	kd.stampSession(sess)                  // the name and kind ride every handshake and registration
	kd.mu.Lock()
	oldSess := kd.session
	kd.session = sess
	kd.mu.Unlock()
	kd.rollSessionWire(oldSess)
	kd.identityOpts = opts
	kd.identityConfig = configDir
	regKey := opts.ExternalMaster
	if len(regKey) == 0 {
		regKey = []byte(id.Fingerprint)
	}
	kd.registryKey = regKey
	kd.dlRegistry = newDownloadRegistry(configDir, regKey)
	kd.completed = newCompletedStore(configDir, regKey)
	kd.sharedStore = newSharedFilesStore(configDir, regKey)
	kd.teleportStore = newTeleportOffersStore(configDir, regKey)

	kd.refreshSession = func() *session.Session {
		s, err := session.InitSessionWithKeys(kd.logger, id.Keys, outPort, inPort)
		if err != nil {
			logger.Error("Failed to refresh persistent session", "error", err)
			return nil
		}
		s.ExtraFoldConns = kd.quicFoldConns // Fold rounds cover the QUIC lane too.
		kd.stampSession(s)
		return s
	}
	kd.loadInvites() // the invites an earlier run still waited on

	logger.Info("Persistent identity enabled", "fingerprint", id.Fingerprint)
	return nil
}

// SavedIdentityError returns what to tell the user when EnablePersistentIdentity
// failed with err although configDir holds an identity: a program that goes on
// has a temporary code and no contacts, and its friends cannot find it. It
// returns nil when there is no saved identity to lose.
func SavedIdentityError(configDir string, err error) error {
	if err == nil || !identity.Saved(configDir) {
		return nil
	}
	return fmt.Errorf("the identity saved in %s cannot be used: %w. Nothing in the folder was replaced. "+
		"Fix the cause and start again, or set KD_INCOGNITO=1 to start with a temporary code and no contacts", configDir, err)
}

// EnablePersistentIdentityDefault calls EnablePersistentIdentity with zero-value
// EnableOpts: keychain or file tier, no passphrase.
func (kd *KeibiDrop) EnablePersistentIdentityDefault(configDir string) error {
	return kd.EnablePersistentIdentity(configDir, EnableOpts{})
}

// ToggleIncognito switches between persistent and ephemeral identity. Enabling
// generates fresh ephemeral keys. Disabling restores the persistent keys.
// It returns the new fingerprint.
func (kd *KeibiDrop) ToggleIncognito(incognito bool, configDir string) (string, error) {
	// A toggle replaces the session and the address book, which a connect in
	// flight reads on its own goroutine. Finish or cancel that connect first.
	if kd.connectInFlight.Load() {
		return "", ErrConnectInProgress
	}
	if incognito {
		kd.Incognito = true
		outPort := kd.session.DefaultOutboundPort
		inPort := kd.session.DefaultInboundPort
		sess, err := session.InitSession(kd.logger, outPort, inPort)
		if err != nil {
			return "", fmt.Errorf("init ephemeral session: %w", err)
		}
		sess.ExtraFoldConns = kd.quicFoldConns // Fold rounds cover the QUIC lane too.
		kd.stampSession(sess)                  // incognito: the kind only, no name
		kd.mu.Lock()
		oldSess := kd.session
		kd.session = sess
		kd.mu.Unlock()
		kd.rollSessionWire(oldSess)
		kd.refreshSession = func() *session.Session {
			s, err := session.InitSession(kd.logger, outPort, inPort)
			if err != nil {
				kd.logger.Error("Failed to refresh ephemeral session", "error", err)
				return nil
			}
			s.ExtraFoldConns = kd.quicFoldConns // Fold rounds cover the QUIC lane too.
			kd.stampSession(s)
			return s
		}
		return sess.OwnFingerprint, nil
	}

	kd.Incognito = false
	if err := kd.EnablePersistentIdentity(configDir, kd.identityOpts); err != nil {
		kd.logger.Warn("Failed to restore persistent identity", "error", err)
		fp := ""
		if kd.session != nil {
			fp = kd.session.OwnFingerprint
		}
		return fp, err
	}
	return kd.Identity.Fingerprint, nil
}

type PeerRegistration struct {
	Fingerprint string            `json:"fingerprint"`
	PublicKeys  map[string]string `json:"public_keys"` // base64 encoded
	Listen      *ConnectionHint   `json:"listen"`
	// Listen4 is the same listener at the public IPv4 the relay saw this peer on,
	// with the relay's verdict on it. Omitted before a probe answered over IPv4;
	// older peers omit it always.
	Listen4    *ConnectionHint `json:"listen4,omitempty"`
	Reverse    *ConnectionHint `json:"reverse,omitempty"`
	LocalAddrs []string        `json:"local_addrs,omitempty"` // LAN IPs (192.168.x.x, fe80::x) for same-network detection
	Timestamp  int64           `json:"timestamp"`
	// MixedLegs is a capability: this peer keeps a direct leg a joiner opened when the
	// joiner's inbound is blocked, and bridges only its own outbound. A joiner reads
	// it before deciding to keep its leg; older peers omit it, which decodes as false.
	MixedLegs bool `json:"mixed_legs,omitempty"`
	// Version, Caps, Name and Kind are the handshake's fields, inside the
	// encrypted blob, so a joiner knows the creator before it dials. Peers at
	// 0.5.0 and 0.5.1 omit them (Version 0).
	Version int      `json:"version,omitempty"`
	Caps    []string `json:"caps,omitempty"`
	Name    string   `json:"name,omitempty"`
	Kind    string   `json:"kind,omitempty"`
}

type ConnectionHint struct {
	IP    string `json:"ip"`             // Public IP address, v4 or v6.
	Port  int    `json:"port"`           // Where the peer listens.
	IPv6  bool   `json:"ipv6"`           // True when this hint prefers IPv6.
	Proto string `json:"proto"`          // For example "tcp".
	Note  string `json:"note,omitempty"` // Optional: NAT behavior notes.
	// InboundBlocked means nothing reaches the address above, so a dial only burns the
	// timeout. It rides inside the encrypted blob, so the relay never sees it. Older
	// peers omit it, which decodes as false.
	InboundBlocked bool `json:"inbound_blocked,omitempty"`
}

// EncryptedRegistration is the relay-visible payload, an opaque blob. Only peers
// with the shared room password can decrypt it.
type EncryptedRegistration struct {
	Blob   string `json:"blob"`             // base64-encoded ChaCha20-Poly1305 ciphertext
	Bridge string `json:"bridge,omitempty"` // relay-suggested bridge address (e.g., "fra1.bridge.keibisoft.com:26600")
	// Bridges is the walk order: Bridge first, then the others nearest first,
	// the same list for both peers. A 0.5.x relay leaves it out.
	Bridges []string `json:"bridges,omitempty"`
	Tier    string   `json:"tier,omitempty"`   // bandwidth tier: "free", "priority" (relay metadata, not encrypted)
	Busy    bool     `json:"busy,omitempty"`   // assigned bridge is in contention right now
	Notice  string   `json:"notice,omitempty"` // server-controlled text shown to the user with busy
}

// ErrorMapperFunc maps server status errors to semantic errors.
type ErrorMapperFunc func(statusCode int, err error) error

// InboundPort returns the port this instance listens on for incoming connections.
func (kd *KeibiDrop) InboundPort() int { return kd.inboundPort }

// PeerRefusedWrites returns how many local changes the peer refused because
// its share is read-only. Non-zero means the mount shows bytes the peer does
// not hold.
func (kd *KeibiDrop) PeerRefusedWrites() uint64 { return kd.peerRefusedWrites.Load() }

// WireStats sums bytes over the CURRENT conns: the session's two TCP conns
// plus the live QUIC control lanes. A reconnect, re-handshake, or lane change
// replaces conns and their counters vanish with them, so this is bytes since
// the current connections were installed, not a session total. WireStatsTotal
// is the figure that survives replacement.
func (kd *KeibiDrop) WireStats() (bytesSent, bytesRecv uint64) {
	kd.mu.Lock()
	sess := kd.session
	kd.mu.Unlock()
	if sess == nil {
		return 0, 0
	}
	conns := []*session.SecureConn{sess.InboundConn(), sess.OutboundConn()}
	conns = append(conns, kd.quicFoldConns()...)
	for _, c := range conns {
		if c == nil {
			continue
		}
		bs, br, _, _ := c.GetStats()
		bytesSent += bs
		bytesRecv += br
	}
	return bytesSent, bytesRecv
}

// WireStatsTotal returns bytes moved this daemon run: retired sessions and
// demoted lanes plus everything the live conns carry. Unlike WireStats it
// survives reconnects, re-handshakes, and QUIC lane changes. Known gap: an
// accepted-side QUIC conn replaced by a newer accept is not rolled up.
func (kd *KeibiDrop) WireStatsTotal() (bytesSent, bytesRecv uint64) {
	kd.mu.Lock()
	sess := kd.session
	kd.mu.Unlock()
	bytesSent, bytesRecv = kd.wireBaseSent.Load(), kd.wireBaseRecv.Load()
	if sess != nil {
		bs, br := sess.WireTotals()
		bytesSent += bs
		bytesRecv += br
	}
	for _, c := range kd.quicFoldConns() {
		if c == nil {
			continue
		}
		bs, br, _, _ := c.GetStats()
		bytesSent += bs
		bytesRecv += br
	}
	return bytesSent, bytesRecv
}

// rollSessionWire folds a retiring session's wire totals into the daemon
// base before the session pointer is dropped.
func (kd *KeibiDrop) rollSessionWire(sess *session.Session) {
	if sess == nil {
		return
	}
	bs, br := sess.WireTotals()
	kd.wireBaseSent.Add(bs)
	kd.wireBaseRecv.Add(br)
}

// UpgradeListenerDualStack replaces the IPv6-only listener with a dual-stack one.
// Local mode uses it: LAN discovery needs IPv4 connectivity.
func (kd *KeibiDrop) UpgradeListenerDualStack() error {
	kd.mu.Lock()
	defer kd.mu.Unlock()
	if kd.listener != nil {
		kd.listener.Close()
	}
	addr := net.JoinHostPort("", strconv.Itoa(kd.inboundPort))
	ln, err := listenInbound("tcp", addr)
	if err != nil {
		return err
	}
	kd.listener = ln
	return nil
}

// DowngradeListenerIPv6Only replaces the dual-stack listener with an IPv6-only
// listener when local mode ends.
func (kd *KeibiDrop) DowngradeListenerIPv6Only() error {
	kd.mu.Lock()
	defer kd.mu.Unlock()
	if kd.listener != nil {
		kd.listener.Close()
	}
	addr := net.JoinHostPort("::", strconv.Itoa(kd.inboundPort))
	ln, err := listenInbound("tcp6", addr)
	if err != nil {
		return err
	}
	kd.listener = ln
	return nil
}

// IsRunning returns whether the KeibiDrop instance is in a connected session.
func (kd *KeibiDrop) IsRunning() bool {
	return kd.running.Load()
}

// Start signals the Run loop to begin a session.
func (kd *KeibiDrop) Start() {
	kd.signals <- Start
}

// Stop cleanly disconnects the current session. Run() continues after cleanup,
// ready for the next CreateRoom/JoinRoom. Thread-safe.
func (kd *KeibiDrop) Stop() {
	logger := kd.logger.With("method", "stop")
	kd.mu.Lock()
	if !kd.running.Load() {
		kd.mu.Unlock()
		logger.Info("Stop called but not running, returning")
		return
	}
	done := make(chan struct{})
	kd.stopDone = done
	cancel := kd.Cancel
	kd.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		logger.Warn("Stop timed out, forcing cleanup")
		kd.running.Store(false)
		kd.mu.Lock()
		kd.stopDone = nil
		kd.mu.Unlock()
	}
}

// cancelContext cancels the current context under mutex protection.
func (kd *KeibiDrop) cancelContext() {
	kd.mu.Lock()
	cancel := kd.Cancel
	parent := kd.parentCtx
	kd.mu.Unlock()
	if cancel == nil {
		return
	}
	// A disconnect ends the session only. The 0.4.8 desktop app stored its
	// process cancel in Cancel, and the first disconnect of every run ended the
	// presence heartbeat, the auto-connect watchdog and the samplers without a
	// line in the log. Name it when this call is what ends that context; a
	// frontend that ended it itself at exit is not the mistake.
	parentAlive := parent != nil && parent.Err() == nil
	cancel()
	if parentAlive && parent.Err() != nil {
		kd.logger.Error("The session cancel ended the frontend's process context; every loop on it is gone until restart")
	}
}

// Shutdown permanently stops the Run goroutine. Use it for app exit. For a
// temporary disconnect, use Stop. Safe to call many times from any goroutine.
func (kd *KeibiDrop) Shutdown() {
	select {
	case <-kd.shutdown:
		// Already closed. Nothing to do.
	default:
		kd.shutdownOnce.Do(func() { close(kd.shutdown) })
	}
	kd.cancelContext()
}

// ShutdownAndWait is Shutdown, then a wait of up to timeout for Run to return:
// the FUSE mount is gone and the listener closed. A process that exits before
// that, mid-unmount, stays alive on macOS for the 60 s macFUSE timeout and keeps
// its port bound (BUGS 36). It reports whether Run returned in time.
func (kd *KeibiDrop) ShutdownAndWait(timeout time.Duration) bool {
	kd.Shutdown()
	select {
	case <-kd.runExited:
		return true
	case <-time.After(timeout):
		return false
	}
}

// Run is the main loop. Call it as a goroutine.
func (kd *KeibiDrop) Run() {
	logger := kd.logger.With("method", "run-state")
	if !kd.IsFUSE {
		// A no-FUSE sharer serves files from disk: announce their edits.
		go kd.watchSharedFiles(kd.ctx, shareWatchInterval)
	}
	for {
		select {
		case <-kd.ctx.Done():
			logger.Info("Stopping KeibiDrop run instance (ctx cancelled)")
			// Signal teardown before joining the resilience goroutines, so a still-running
			// onReconnected stops instead of rebuilding the stack this teardown nils.
			kd.tearingDown.Store(true)
			// End a connect still in flight before this teardown nils what it uses.
			kd.endConnectInFlight()
			kd.StopConnectionResilience()
			// Nil the resilience handles under kd.mu: onDisconnect and onRekeyNeeded snapshot
			// them under the same lock, so these writes pair with those reads. Bare
			// assignments only, so kd.mu never spans a blocking call.
			kd.mu.Lock()
			kd.HealthMonitor = nil
			kd.ReconnectManager = nil
			kd.RelayKeepalive = nil
			kd.mu.Unlock()
			// Swap out the gRPC stack under kd.mu. The reconnect-rebuild path publishes the
			// same fields, so it gets a happens-before instead of a race. Stop and Close
			// run on the locals outside the lock.
			kd.mu.Lock()
			oldServer := kd.grpcServer
			oldConn := kd.grpcClientConn
			kd.grpcServer = nil
			kd.grpcClientConn = nil
			kd.KDClient = nil
			kd.KDSvc = nil
			kd.mu.Unlock()
			// Stop and Close are safe here: handleNotifyDisconnect waits grpcDisconnectGraceDelay
			// before it cancels the context, so the DISCONNECT response has flushed.
			if oldServer != nil {
				oldServer.Stop()
			}
			if oldConn != nil {
				oldConn.Close()
			}
			kd.StopQUICControlChannel()
			// Nil the session under kd.mu. The detached resume goroutine and onRekeyNeeded
			// snapshot kd.session under the same lock, so they never race this write.
			prevPeerFP := ""
			kd.mu.Lock()
			if kd.session != nil {
				prevPeerFP = kd.session.ExpectedPeerFingerprint
			}
			kd.session = nil
			kd.mu.Unlock()
			kd.resetClockSkew()
			kd.PeerIPv6IP = ""
			kd.PeerIPv4IP = ""
			kd.peerDialedIP.Store("")

			// Permanent shutdown: close the listener and exit.
			select {
			case <-kd.shutdown:
				if kd.FS != nil {
					kd.FS.Unmount()
				}
				// Close+nil under kd.mu: CreateRoom/JoinRoom's local-mode accept snapshots
				// the listener under the same lock, so this write pairs with those reads.
				// Bare assignment inside the lock, Close() outside, so kd.mu never spans
				// a blocking call.
				kd.mu.Lock()
				ln := kd.listener
				kd.listener = nil
				kd.mu.Unlock()
				if ln != nil {
					ln.Close()
				}
				kd.running.Store(false)
				kd.mu.Lock()
				done := kd.stopDone
				kd.stopDone = nil
				kd.mu.Unlock()
				if done != nil {
					close(done)
				}
				logger.Info("Run loop: permanent shutdown")
				if kd.runExited != nil { // Nil in tests that build a bare KeibiDrop.
					select {
					case <-kd.runExited:
					default:
						close(kd.runExited)
					}
				}
				return
			default:
			}

			// Temporary disconnect: refresh session and context. Preserve LocalFiles tagged
			// with the peer identity, so only the same peer gets them back on reconnect.
			prevLocal := kd.SyncTracker.LocalFiles
			// Compute the fresh session outside kd.mu, because keygen is slow. Swap under
			// the lock, so background readers snapshot a consistent pointer.
			newSess := kd.refreshSession()
			kd.stampSession(newSess)
			kd.mu.Lock()
			oldSess := kd.session
			kd.session = newSess
			kd.mu.Unlock()
			kd.rollSessionWire(oldSess)
			kd.resetRelaySignals()
			kd.SyncTracker = synctracker.NewSyncTracker()
			kd.lastSharedPeerFP = prevPeerFP
			kd.lastSharedFiles = prevLocal
			kd.activeDownloadsMu.Lock()
			for _, cancel := range kd.activeDownloads {
				cancel()
			}
			kd.activeDownloads = make(map[string]context.CancelFunc)
			kd.activeBitmaps = make(map[string]*filesystem.ChunkBitmap)
			kd.activeDownloadsMu.Unlock()
			ctx, c := context.WithCancel(context.Background())
			kd.running.Store(false)
			kd.mu.Lock()
			kd.ctx = ctx
			kd.Cancel = c
			done := kd.stopDone
			kd.stopDone = nil
			kd.mu.Unlock()
			if done != nil {
				close(done)
			}
			continue
		case s := <-kd.signals:
			if s == Start {
				logger.Info("Signal start")
				if kd.session == nil || kd.session.InboundConn() == nil {
					logger.Warn("Nil session")
					continue
				}

				logger.Info("Signal start success")

				go func() {
					err := kd.startGRPCServer()
					if err != nil {
						logger.Error("Failed to start gRPC server", "error", err)
					}
				}()

				// Wait for filesystem setup or context cancellation.
				select {
				case <-kd.filesystemReady:
				case <-kd.ctx.Done():
					logger.Info("Context cancelled while waiting for filesystem")
					continue
				}

				// Mark running before the blocking Mount call, so external code observes the
				// running to not-running transition on disconnect.
				kd.running.Store(true)

				// Snapshot KDSvc under kd.mu: startGRPCServer publishes it under
				// the same lock on another goroutine. filesystemReady does not
				// order that publish (the client dial it gates on goes to the
				// PEER's server), so a one-shot nil read here skipped the mount
				// for the whole session. Wait for the publish, bounded; on
				// timeout fall through to the no-FS park as before.
				kd.mu.Lock()
				svc := kd.KDSvc
				kd.mu.Unlock()
				svcDeadline := time.Now().Add(10 * time.Second)
				for svc == nil && kd.ctx.Err() == nil && time.Now().Before(svcDeadline) {
					time.Sleep(5 * time.Millisecond)
					kd.mu.Lock()
					svc = kd.KDSvc
					kd.mu.Unlock()
				}
				if kd.FS != nil && svc != nil {
					svc.SetFS(kd.FS)
					// ADD_FILE notifies that raced this publish landed only in
					// SyncTracker. Fold them into the tree before serving.
					kd.BackfillRemoteFilesIntoFS()
					// A host from an earlier session is watched, not mounted over.
					kd.mountLoop(kd.ctx, logger)
				} else {
					logger.Warn("No FS to mount")
					<-kd.ctx.Done()
				}
				continue
			}
		}
	}
}
