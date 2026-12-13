package service

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A reader that cancels its stream is the normal end of a read, not a server
// error: both receive loops of Read log it at debug.
func TestPeerCancelled(t *testing.T) {
	type cancelCase struct {
		err  error
		want bool
	}
	cases := []cancelCase{
		{context.Canceled, true},
		{fmt.Errorf("recv: %w", context.Canceled), true},
		{status.Error(codes.Canceled, "context canceled"), true},
		{status.Error(codes.Unavailable, "transport is closing"), false},
		{errors.New("broken pipe"), false},
	}
	testkit.RunTable(t, cases, func(c cancelCase) string { return fmt.Sprint(c.err) },
		func(t *testing.T, c cancelCase) error {
			if got := peerCancelled(c.err); got != c.want {
				t.Errorf("peerCancelled(%v) = %v, want %v", c.err, got, c.want)
			}
			return nil
		})
}
