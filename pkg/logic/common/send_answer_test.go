// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
)

// A request to send lasts until the sender stops waiting, counted from the
// sender's knock: this device may poll the knock up to a presence tick late,
// and a knock that comes after the wait raises nothing.
func TestSendRequestLife_EndsWhenTheSenderStopsWaiting(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	type c struct {
		name   string
		sentAt int64
		want   time.Duration
	}
	testkit.RunTable(t, []c{
		{"a knock with no time lasts the whole wait", 0, SendAnswerWait},
		{"polled at once", now.Unix(), SendAnswerWait},
		{"polled 25 s late", now.Add(-25 * time.Second).Unix(), SendAnswerWait - 25*time.Second},
		{"polled after the wait", now.Add(-SendAnswerWait - time.Second).Unix(), -time.Second},
		{"a clock ahead of ours is held to the wait", now.Add(90 * time.Second).Unix(), SendAnswerWait},
	}, func(x c) string { return x.name }, func(t *testing.T, x c) error {
		if got := sendRequestLife(x.sentAt, now); got != x.want {
			return fmt.Errorf("sendRequestLife = %s, want %s", got, x.want)
		}
		return nil
	})
}

// "Bob did not answer." is the sentence the person reads, and it is ErrNoAnswer
// for the callers that branch on it (kd maps it to the timeout code).
func TestNoAnswerError_NamesTheFriend(t *testing.T) {
	err := error(noAnswerError{name: "Bob"})
	if err.Error() != "Bob did not answer." {
		t.Fatalf("got %q", err.Error())
	}
	if !errors.Is(err, ErrNoAnswer) {
		t.Fatal("noAnswerError must unwrap to ErrNoAnswer")
	}
}
