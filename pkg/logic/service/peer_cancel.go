package service

import (
	"context"
	"errors"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// peerCancelled reports whether a stream ended because the peer cancelled it.
// That is how a reader ends a stream once it has the bytes it needs, so it is
// not an error.
func peerCancelled(err error) bool {
	return errors.Is(err, context.Canceled) || status.Code(err) == codes.Canceled
}
