// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

package common

import (
	"errors"
	"fmt"
	"net/http"
)

var (
	ErrNilPointer                    = errors.New("nil pointer")
	ErrEmptyFingerprint              = errors.New("fingerprint is empty")
	ErrInvalidLength                 = errors.New("invalid length")
	ErrRelayAtMaximumCapacity        = errors.New("relay at maximum capacity")
	ErrMissingFingerprint            = errors.New("missing fingerprint header")
	ErrInvalidPayload                = errors.New("invalid registration payload")
	ErrMissingKeys                   = errors.New("missing public keys")
	ErrInvalidFingerprint            = errors.New("invalid fingerprint format")
	ErrServerError                   = errors.New("server error")
	ErrTemporaryRetry                = errors.New("temporary network issue")
	ErrTimeoutReached                = errors.New("timeout reached")
	ErrConnectCancelled              = errors.New("connect cancelled")
	ErrFingerprintMismatch           = errors.New("fingerprint mismatch")
	ErrRelayAtFullCapacityRetryLater = errors.New("relay at full capacity, retry later")
	ErrNotFound                      = errors.New("not found")
	ErrPeerNotOnRelay                = errors.New("peer not found on relay")
	ErrInvalidResponse               = errors.New("invalid response")
	ErrInvalidIP                     = errors.New("invalid IP")
	ErrSessionNotEstablished         = errors.New("session not established")
	ErrFilesystemAlreadyMounted      = errors.New("filesystem already mounted")
	ErrNilFilesystem                 = errors.New("filesystem not mounted")
	ErrAlreadyRunning                = errors.New("already running")
	ErrConnectInProgress             = errors.New("a connect is already in progress")
	ErrInvalidSession                = errors.New("invalid session")
	ErrIdenticalFingerprints         = errors.New("own and peer fingerprints are identical")
	ErrDownloadPaused                = errors.New("download paused")
	ErrDownloadInProgress            = errors.New("this file is already downloading")
	ErrListenerNotOpen               = errors.New("can't accept a peer connection right now, please try again")
	// ErrNoLocalTiebreak: in local mode the friend's key comes with the
	// handshake ("TOFU"), so no fingerprint orders the two sides. The names
	// that discovery finds pick the role (DecideLocalRole).
	ErrNoLocalTiebreak = errors.New("local mode: the friend was not found by discovery; discover on both sides, then connect")
	// ErrIncompleteTransfer: announced chunks never arrived or a frame did not
	// fit its chunk; the partial file and its sidecar stay. Its text must not
	// hold a phrase the kd and kdmcp classifiers map, such as "not found".
	ErrIncompleteTransfer = errors.New("the file changed on the other side while it was downloading, ask them to share it again")
)

// The relay's refusals, as every front end shows them.
//
//nolint:staticcheck // ST1005: user-facing sentences, shown as is.
var (
	ErrServerAtCapacity = errors.New("The relay is busy right now. Try again in a minute.")
	ErrRateLimitHit     = errors.New("The relay got too many requests from this network. Try again in a minute.")
)

func RegisterErrorMapper(statusCode int, err error) error {
	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}

	switch statusCode {
	case http.StatusNotFound:
		return ErrNotFound
	case http.StatusBadRequest:
		return ErrInvalidPayload
	case http.StatusConflict:
		return ErrTemporaryRetry
	case http.StatusInternalServerError:
		return ErrServerError
	case http.StatusTooManyRequests:
		return ErrRateLimitHit
	case http.StatusServiceUnavailable:
		return ErrServerAtCapacity
	default:
		return fmt.Errorf("unexpected HTTP status %d", statusCode)
	}
}
