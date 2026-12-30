// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
//
// ABOUTME: Busy, like a phone call: a device in a session with someone else
// ABOUTME: tells a caller so through the knock mailbox, and the call ends at once.

package common

import (
	"context"
	"errors"
	"time"

	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
)

// IntentBusy is the knock that answers a caller: this device is in a session
// with someone else. A build that does not know it drops it.
const IntentBusy = "busy"

// ErrFriendBusy ends a call whose friend is in a session with someone else.
var ErrFriendBusy = errors.New("the friend is connected with someone else")

// busyError names the friend for the person.
type busyError struct{ name string }

func (e busyError) Error() string {
	return e.name + " is connected with someone else right now. Try again later."
}

func (e busyError) Unwrap() error { return ErrFriendBusy }

// outCall is a connect that waits for a contact's answer: an invite answer, a
// knock to connect or to send. busy is set when that contact says it is busy,
// or to ErrConnectCancelled when the person here cancels.
type outCall struct {
	busy error              // under kd.mu
	ctx  context.Context    // done when the call ends or the person cancels
	stop context.CancelFunc // ends ctx
}

// beginCall records a call to fp until the returned end runs. The caller
// registers it before the answer or the knock goes out, so a busy word that
// comes back at once finds it.
func (kd *KeibiDrop) beginCall(fp string) (end func()) {
	c := &outCall{}
	c.ctx, c.stop = context.WithCancel(context.Background())
	kd.mu.Lock()
	if kd.calls == nil {
		kd.calls = make(map[string]*outCall)
	}
	kd.calls[fp] = c
	kd.mu.Unlock()
	return func() {
		kd.mu.Lock()
		if kd.calls[fp] == c {
			delete(kd.calls, fp)
		}
		kd.mu.Unlock()
		c.stop()
	}
}

// cancelCalls ends the calls of this device for the person who cancels. A
// connect that has not started yet then does not start (beginConnect).
func (kd *KeibiDrop) cancelCalls() {
	kd.mu.Lock()
	defer kd.mu.Unlock()
	for _, c := range kd.calls {
		if c.busy == nil {
			c.busy = ErrConnectCancelled
		}
		c.stop()
	}
}

// callContext is the context of the call to fp.
func (kd *KeibiDrop) callContext(fp string) context.Context {
	kd.mu.Lock()
	defer kd.mu.Unlock()
	if c := kd.calls[fp]; c != nil {
		return c.ctx
	}
	return context.Background()
}

// callBusy returns why the call to fp ended, or nil.
func (kd *KeibiDrop) callBusy(fp string) error {
	kd.mu.Lock()
	defer kd.mu.Unlock()
	return kd.callBusyLocked(fp)
}

// callBusyLocked is callBusy under kd.mu.
func (kd *KeibiDrop) callBusyLocked(fp string) error {
	if c := kd.calls[fp]; c != nil {
		return c.busy
	}
	return nil
}

// callingFriend reports whether this device calls fp and waits for the answer.
func (kd *KeibiDrop) callingFriend(fp string) bool {
	kd.mu.Lock()
	defer kd.mu.Unlock()
	c := kd.calls[fp]
	return c != nil && c.busy == nil
}

// calling reports whether a call waits for an answer.
func (kd *KeibiDrop) calling() bool {
	kd.mu.Lock()
	defer kd.mu.Unlock()
	return len(kd.calls) > 0
}

// onBusyWord ends this device's call to fp. Anyone who holds both codes can
// seal the word, so it changes no contact, no trust and no running session.
func (kd *KeibiDrop) onBusyWord(fp string) {
	logger := kd.logger.With("method", "busy-word", "peer", identity.ShortCode(fp))
	if kd.IsRunning() {
		logger.Info("Busy word during a session; ignored")
		return
	}
	name := "Your friend"
	if kd.AddressBook != nil {
		if c := kd.AddressBook.Lookup(fp); c != nil {
			name = c.Label()
		}
	}
	kd.mu.Lock()
	c := kd.calls[fp]
	if c == nil {
		kd.mu.Unlock()
		logger.Info("Busy word from a device this one does not call; ignored")
		return
	}
	if c.busy == nil {
		c.busy = busyError{name: name}
	}
	// Under kd.mu, so a connect that starts now sees the word (beginConnect).
	p := kd.inflight
	if p != nil && p.peerFP == fp {
		kd.connectCancelled.Store(true)
		p.abortCancel()
	} else {
		p = nil
	}
	kd.mu.Unlock()
	logger.Info("The friend is in a session with someone else; the call ends")
	if p != nil {
		go kd.breakAccept(p)
	}
}

// breakAccept ends a wait of p parked in Accept, which no cancel reaches: the
// listener's deadline is now until p returns, as in endConnectInFlight.
func (kd *KeibiDrop) breakAccept(p *inflightConnect) {
	kd.mu.Lock()
	dl, _ := kd.listener.(deadlineListener)
	kd.mu.Unlock()
	if dl == nil {
		return
	}
	_ = dl.SetDeadline(time.Now())
	select {
	case <-p.done:
	case <-time.After(connectTeardownWait):
	}
	_ = dl.SetDeadline(time.Time{})
}

// engagedWithOther reports whether a session with a device other than fp runs,
// or a person's connect to another device is in flight.
func (kd *KeibiDrop) engagedWithOther(fp string) bool {
	if kd.busyWithOther(fp) {
		return true
	}
	kd.mu.Lock()
	defer kd.mu.Unlock()
	p := kd.inflight
	return p != nil && p.origin == originUser && p.peerFP != "" && p.peerFP != fp
}

// sendBusy tells fp that this device is in a session with someone else, so
// fp's connect ends now and not at its timeout.
func (kd *KeibiDrop) sendBusy(fp string) {
	go func() {
		if err := kd.postKnock(fp, IntentBusy, nil); err != nil {
			kd.logger.Info("Busy word not posted", "method", "busy-word", "peer", identity.ShortCode(fp), "error", err)
		}
	}()
}

// kickKnockPoll starts a knock poll for the contacts no poll in flight
// carries, such as one saved a moment ago. It never cancels a poll: a knock
// the relay already handed out would be lost.
func (kd *KeibiDrop) kickKnockPoll() {
	if kd.parentCtx == nil {
		return
	}
	go kd.pollKnocksFor(kd.parentCtx, func(fp string) bool {
		kd.mu.Lock()
		defer kd.mu.Unlock()
		return kd.knockCarried[fp] == 0
	})
}

// carryKnocks adds n to the polls in flight that carry each code of byToken.
func (kd *KeibiDrop) carryKnocks(byToken map[string]string, n int) {
	kd.mu.Lock()
	defer kd.mu.Unlock()
	if kd.knockCarried == nil {
		kd.knockCarried = make(map[string]int)
	}
	for _, fp := range byToken {
		kd.knockCarried[fp] += n
		if kd.knockCarried[fp] <= 0 {
			delete(kd.knockCarried, fp)
		}
	}
}
