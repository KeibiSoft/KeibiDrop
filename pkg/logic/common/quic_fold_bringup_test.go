// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: Fold rounds that land while the QUIC lane comes up. Both ends of a lane conn
// ABOUTME: must follow a round from their first byte, as the two TCP conns do.

package common

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	cpb "github.com/KeibiSoft/KeibiDrop/pkg/transport/proto/control"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// laneEngines are the dial engines of a lane test. Off macOS both rows dial with
// quic-go; on macOS the default row dials with Network.framework.
var laneEngines = []struct{ name, env string }{
	{"quic-go", "go"},
	{"default", ""},
}

// foldLanePeer is one peer of a direct QUIC lane: a KeibiDrop with the fields the lane
// and the fold set read. Its session feeds the fold set as in production.
func foldLanePeer(t *testing.T, s *session.Session) *KeibiDrop {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	kd := &KeibiDrop{logger: testkit.TestLogger(t), session: s, ctx: ctx}
	kd.quicGen.Store(1) // the bring-up the tests' dials belong to
	s.ExtraFoldConns = kd.quicFoldConns
	t.Cleanup(func() {
		cancel()
		kd.StopQUICControlChannel()
	})
	return kd
}

// listenFoldLane starts kd's lane listener and a control server. onAccept runs inside
// Accept, after the conn joined the fold set and before the server writes to it.
// died closes when the first accepted conn closes.
func listenFoldLane(t *testing.T, kd *KeibiDrop, onAccept func()) (*quicControlListener, <-chan struct{}) {
	t.Helper()
	ln, err := ListenQUICControl(kd.session, "127.0.0.1:0")
	require.NoError(t, err)
	qln, ok := ln.(*quicControlListener)
	require.True(t, ok)
	watch := &closeWatchListener{Listener: qln.Listener, died: make(chan struct{})}
	qln.Listener = watch
	qln.onAccept = onAccept
	kd.mu.Lock()
	kd.quicControlLn = qln
	kd.mu.Unlock()
	srv := grpc.NewServer(kdServerOptions()...)
	cpb.RegisterControlServer(srv, quicControlService{kd: kd})
	go func() { _ = srv.Serve(qln) }()
	t.Cleanup(srv.Stop)
	return qln, watch.died
}

// closeWatchListener closes died when its first accepted conn closes. A test sees a
// dead lane conn at once, not after the verification budget.
type closeWatchListener struct {
	net.Listener
	first sync.Once
	died  chan struct{}
}

func (l *closeWatchListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.first.Do(func() { c = &closeWatchConn{Conn: c, died: l.died} })
	return c, nil
}

type closeWatchConn struct {
	net.Conn
	once sync.Once
	died chan struct{}
}

func (c *closeWatchConn) Close() error {
	c.once.Do(func() { close(c.died) })
	return c.Conn.Close()
}

// splitFoldClient runs the responder's half of a fold round and holds the reply until
// release closes. A test can then put the two halves of one round apart.
type splitFoldClient struct {
	bindings.KeibiServiceClient
	responder *session.Session
	answered  chan<- struct{}
	release   <-chan struct{}
}

func (c splitFoldClient) Rekey(ctx context.Context, req *bindings.RekeyRequest, _ ...grpc.CallOption) (*bindings.RekeyResponse, error) {
	resp, err := c.responder.RespondToFold(req)
	close(c.answered)
	select {
	case <-c.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return resp, err
}

// dialSC returns kd's live dial-side lane conn.
func dialSC(kd *KeibiDrop) *session.SecureConn {
	kd.mu.Lock()
	defer kd.mu.Unlock()
	return kd.quicControlSC
}

// A round lands after the listener accepts and before the dialer verifies. The listener
// initiates, so it folds its first frame on the conn. If the dialing end cannot open it,
// the conn dies and the lane stays down for the verification budget.
func TestQUICLane_FoldAtAcceptReachesTheDialingEnd(t *testing.T) {
	for _, engine := range laneEngines {
		t.Run(engine.name, func(t *testing.T) {
			t.Setenv("KD_QUIC_ENGINE", engine.env)
			alice, bob := handshakenSessionPair(t)
			initiator, responder := alice, bob
			if !alice.IsFoldInitiator() {
				initiator, responder = bob, alice
			}
			kdL := foldLanePeer(t, initiator) // listens, folds at once
			kdD := foldLanePeer(t, responder) // dials, still verifying

			var once sync.Once
			folded := make(chan error, 1)
			qln, died := listenFoldLane(t, kdL, func() {
				once.Do(func() {
					folded <- initiator.InitiateFoldVia(context.Background(), foldRelayClient{responder: responder})
				})
			})

			peer := qln.Addr().String()
			kdD.mu.Lock()
			kdD.quicPeerAddr = peer
			kdD.mu.Unlock()
			up := make(chan bool, 1)
			go func() {
				ok, _ := kdD.dialQUICControlWithRetry(kdD.ctx, 1, peer)
				up <- ok
			}()

			select {
			case ok := <-up:
				require.True(t, ok, "lane up")
			case <-died:
				t.Fatal("lane conn died: the dialing end cannot open the folded frame")
			}
			require.NoError(t, <-folded)
			require.Equal(t, uint64(1), qln.accepts.Load(), "up on the first conn")
			require.Equal(t, uint16(1), qln.LastAccepted().WriterEpoch(), "listener folded")
			require.Equal(t, uint16(1), dialSC(kdD).WriterEpoch(), "dialer folded")
		})
	}
}

// A failed attempt takes its conn out of the fold set. A live conn is in the fold set
// once. A dead conn must not take later rounds.
func TestQUICLane_DialConnLeavesTheFoldSetWhenItFails(t *testing.T) {
	t.Setenv("KD_QUIC_ENGINE", "go")
	alice, bob := handshakenSessionPair(t)
	kdL := foldLanePeer(t, bob)
	kdD := foldLanePeer(t, alice)
	dctx, dcancel := context.WithCancel(kdD.ctx)
	defer dcancel()
	var once sync.Once
	qln, _ := listenFoldLane(t, kdL, func() { once.Do(dcancel) }) // The first attempt dies verifying.

	peer := qln.Addr().String()
	kdD.mu.Lock()
	kdD.quicPeerAddr = peer
	kdD.mu.Unlock()
	ok, err := kdD.dialQUICControlWithRetry(dctx, 1, peer)
	require.False(t, ok)
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, kdD.quicFoldConns(), "failed conn left the fold set")

	ok, err = kdD.dialQUICControlWithRetry(kdD.ctx, 1, peer)
	require.NoError(t, err)
	require.True(t, ok, "lane up")
	conns := kdD.quicFoldConns()
	require.Len(t, conns, 1, "live conn once")
	require.Same(t, dialSC(kdD), conns[0])
}

// bringUpPoint is a moment in a lane bring-up. It fires once.
type bringUpPoint struct {
	once sync.Once
	ch   chan struct{}
}

func (p *bringUpPoint) fire() { p.once.Do(func() { close(p.ch) }) }

// foldDraw places one fold round in a lane bring-up. inAccept 1 or 2 runs the whole
// round inside A's or B's Accept. Else the responder half lands at start and the
// initiator half at release.
type foldDraw struct {
	engine           string
	inAccept         int
	start, release   string
	jitter1, jitter2 time.Duration
}

func (d foldDraw) String() string {
	return fmt.Sprintf("engine=%q inAccept=%d start=%s release=%s jitter=%v/%v",
		d.engine, d.inAccept, d.start, d.release, d.jitter1, d.jitter2)
}

// drawFold draws case i. Case 0 is fixed: its round reaches a live lane conn on every
// run, so the property cannot pass without a fold on the lane.
func drawFold(rng *rand.Rand, i int) foldDraw {
	if i == 0 {
		return foldDraw{engine: "go", start: "pre", release: "up"}
	}
	starts := []string{"pre", "acceptA", "acceptB", "jitter1", "upA", "upB"}
	releases := []string{"start", "acceptA", "acceptB", "jitter2", "upA", "upB", "up"}
	return foldDraw{
		engine:   []string{"go", ""}[rng.IntN(2)],
		inAccept: []int{0, 0, 1, 2}[rng.IntN(4)],
		start:    starts[rng.IntN(len(starts))],
		release:  releases[rng.IntN(len(releases))],
		jitter1:  time.Duration(rng.IntN(3000)) * time.Microsecond,
		jitter2:  time.Duration(rng.IntN(3000)) * time.Microsecond,
	}
}

// envUint reads a non-negative integer from the environment, or def.
func envUint(name string, def uint64) uint64 {
	if v, err := strconv.ParseUint(os.Getenv(name), 10, 64); err == nil {
		return v
	}
	return def
}

// Property: one fold round landing anywhere in a two-way bring-up, with either peer as
// initiator, leaves both lanes up on their first conn and both able to ping. The seed
// is logged; KD_LANE_SEED replays a run, KD_LANE_CASES sets the case count.
func TestQUICLane_FoldAnywhereInBringUpKeepsBothLanes(t *testing.T) {
	seed := envUint("KD_LANE_SEED", uint64(time.Now().UnixNano()))
	cases := int(envUint("KD_LANE_CASES", 24))
	t.Logf("KD_LANE_SEED=%d KD_LANE_CASES=%d", seed, cases)
	rng := rand.New(rand.NewPCG(seed, 0))
	onLane := 0
	for i := range cases {
		d := drawFold(rng, i)
		t.Run(fmt.Sprintf("case%02d", i), func(t *testing.T) {
			if runFoldDraw(t, d) {
				onLane++
			}
		})
	}
	t.Logf("fold reached a lane conn in %d of %d cases", onLane, cases)
	require.Positive(t, onLane, "no case put the fold on a lane conn")
}

// runFoldDraw brings the lane up both ways with one fold round placed by d, checks the
// property and reports whether the fold reached a lane conn.
func runFoldDraw(t *testing.T, d foldDraw) bool {
	t.Setenv("KD_QUIC_ENGINE", d.engine)
	alice, bob := handshakenSessionPair(t)
	kdA, kdB := foldLanePeer(t, alice), foldLanePeer(t, bob)
	initiator, responder := alice, bob
	if !alice.IsFoldInitiator() {
		initiator, responder = bob, alice
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pts := map[string]*bringUpPoint{}
	for _, n := range []string{"pre", "acceptA", "acceptB", "jitter1", "jitter2", "upA", "upB", "up"} {
		pts[n] = &bringUpPoint{ch: make(chan struct{})}
	}
	round := make(chan error, 1)
	var inAccept sync.Once
	hook := func(side int, name string) func() {
		return func() {
			pts[name].fire()
			if d.inAccept == side {
				inAccept.Do(func() {
					round <- initiator.InitiateFoldVia(ctx, foldRelayClient{responder: responder})
				})
			}
		}
	}
	qlnA, diedA := listenFoldLane(t, kdA, hook(1, "acceptA"))
	qlnB, diedB := listenFoldLane(t, kdB, hook(2, "acceptB"))
	if d.inAccept == 0 {
		start, release := pts[d.start], pts[d.start]
		if d.release != "start" {
			release = pts[d.release]
		}
		go func() {
			select {
			case <-start.ch:
			case <-ctx.Done():
				round <- ctx.Err()
				return
			}
			round <- initiator.InitiateFoldVia(ctx,
				splitFoldClient{responder: responder, answered: make(chan struct{}), release: release.ch})
		}()
	}

	addrA, addrB := qlnA.Addr().String(), qlnB.Addr().String()
	kdA.mu.Lock()
	kdA.quicPeerAddr = addrB
	kdA.mu.Unlock()
	kdB.mu.Lock()
	kdB.quicPeerAddr = addrA
	kdB.mu.Unlock()
	upA, upB := make(chan bool, 1), make(chan bool, 1)
	pts["pre"].fire()
	go func() { ok, _ := kdA.dialQUICControlWithRetry(ctx, 1, addrB); upA <- ok }()
	go func() { ok, _ := kdB.dialQUICControlWithRetry(ctx, 1, addrA); upB <- ok }()
	go func() { time.Sleep(d.jitter1); pts["jitter1"].fire() }()
	go func() { time.Sleep(d.jitter2); pts["jitter2"].fire() }()

	for range 2 {
		select {
		case ok := <-upA:
			require.True(t, ok, "A's lane up: %v", d)
			pts["upA"].fire()
		case ok := <-upB:
			require.True(t, ok, "B's lane up: %v", d)
			pts["upB"].fire()
		case <-diedA:
			t.Fatalf("lane conn into A died: %v", d)
		case <-diedB:
			t.Fatalf("lane conn into B died: %v", d)
		}
	}
	pts["up"].fire()
	require.NoError(t, <-round, "fold round: %v", d)
	require.NoError(t, kdA.PingQUICControl(ctx), "A pings: %v", d)
	require.NoError(t, kdB.PingQUICControl(ctx), "B pings: %v", d)
	require.Equal(t, uint64(1), qlnA.accepts.Load(), "A up on the first conn: %v", d)
	require.Equal(t, uint64(1), qlnB.accepts.Load(), "B up on the first conn: %v", d)
	select {
	case <-diedA:
		t.Fatalf("lane conn into A died: %v", d)
	case <-diedB:
		t.Fatalf("lane conn into B died: %v", d)
	default:
	}
	for _, sc := range []*session.SecureConn{dialSC(kdA), dialSC(kdB), qlnA.LastAccepted(), qlnB.LastAccepted()} {
		if sc.WriterEpoch() > 0 {
			return true
		}
	}
	return false
}

// The responder stages its half before the listener accepts. The initiator stages its
// half once the dialing end is live, so it folds its next frame. The accepted end must
// open that frame.
func TestQUICLane_FoldBeforeAcceptReachesTheListeningEnd(t *testing.T) {
	for _, engine := range laneEngines {
		t.Run(engine.name, func(t *testing.T) {
			t.Setenv("KD_QUIC_ENGINE", engine.env)
			alice, bob := handshakenSessionPair(t)
			initiator, responder := alice, bob
			if !alice.IsFoldInitiator() {
				initiator, responder = bob, alice
			}
			kdL := foldLanePeer(t, responder) // listens, accepts after its half
			kdD := foldLanePeer(t, initiator) // dials, folds at once
			qln, died := listenFoldLane(t, kdL, nil)

			answered := make(chan struct{})
			release := make(chan struct{})
			join := testkit.Go(func() error {
				return initiator.InitiateFoldVia(context.Background(),
					splitFoldClient{responder: responder, answered: answered, release: release})
			})
			<-answered // The responder staged. Nothing is accepted yet.

			peer := qln.Addr().String()
			kdD.mu.Lock()
			kdD.quicPeerAddr = peer
			kdD.mu.Unlock()
			ok, err := kdD.dialQUICControlWithRetry(kdD.ctx, 1, peer)
			require.NoError(t, err)
			require.True(t, ok, "lane up")

			close(release)
			require.NoError(t, join())

			pctx, cancel := context.WithTimeout(kdD.ctx, 10*time.Second)
			defer cancel()
			require.NoError(t, kdD.PingQUICControl(pctx), "ping on the folded epoch")
			require.Equal(t, uint16(1), dialSC(kdD).WriterEpoch(), "dialer folded")
			select {
			case <-died:
				t.Fatal("lane conn died: the accepted end cannot open the folded frame")
			default:
			}
		})
	}
}
