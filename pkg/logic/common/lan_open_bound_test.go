// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"errors"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	"github.com/stretchr/testify/require"
)

// stepListener hands out the connections a test feeds it and counts them. A
// deadline in the past ends a waiting Accept, as on a TCP listener.
type stepListener struct {
	conns    chan net.Conn
	accepted atomic.Int32
	mu       sync.Mutex
	expired  chan struct{} // closed while the deadline is in the past
}

func newStepListener() *stepListener {
	return &stepListener{conns: make(chan net.Conn), expired: make(chan struct{})}
}

func (l *stepListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	expired := l.expired
	l.mu.Unlock()
	select {
	case c := <-l.conns:
		l.accepted.Add(1)
		return c, nil
	case <-expired:
		return nil, os.ErrDeadlineExceeded
	}
}

func (l *stepListener) SetDeadline(t time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	select {
	case <-l.expired:
		if t.IsZero() {
			l.expired = make(chan struct{})
		}
	default:
		if !t.IsZero() {
			close(l.expired)
		}
	}
	return nil
}

func (l *stepListener) Close() error   { return nil }
func (l *stepListener) Addr() net.Addr { return &net.TCPAddr{} }

// A device on the network that opens many connections to the open listener
// and sends nothing holds a few goroutines of ours. The rest of its
// connections wait in the listener until a read ends.
func TestOpenLAN_ReadsABoundedNumberOfConnectionsAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		kd := newBareKD()
		kd.session = &session.Session{}
		ln := newStepListener()
		abort := make(chan struct{})
		created := testkit.Go(func() error { return kd.acceptOpenLAN(kd.logger, ln, abort) })

		const opened = 40
		var peers []net.Conn
		stop := make(chan struct{})
		fed := make(chan struct{})
		go func() {
			defer close(fed)
			for range opened {
				c, p := net.Pipe()
				peers = append(peers, p)
				select {
				case ln.conns <- c:
				case <-stop:
					return
				}
			}
		}()

		t.Cleanup(func() {
			close(stop)
			close(abort)
			if err := created(); !errors.Is(err, ErrConnectCancelled) {
				t.Errorf("the create ended with %v, want a cancel", err)
			}
			<-fed
			for _, p := range peers {
				_ = p.Close()
			}
		})

		synctest.Wait() // every goroutine waits: the reads, the acceptor, the feeder
		require.LessOrEqual(t, int(ln.accepted.Load()), maxReadingAttempts, "connections read at once")
	})
}
