// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
//
// ABOUTME: The receiving half of the send flow (0.6.0): a friend's transfer
// ABOUTME: offer is handed to the engine, which applies the trust policy.

package service

import (
	"context"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
)

// TransferOffer receives one offer from the connected peer and hands it to
// OnTransferOffer. The files it names were announced before it, so the
// engine finds them in the tracker.
func (kd *KeibidropServiceImpl) TransferOffer(_ context.Context, req *bindings.TransferOfferRequest) (*bindings.TransferOfferResponse, error) {
	kd.Logger.Info("Transfer offer received", "method", "transfer-offer", "count", req.Count, "bytes", req.Bytes)
	if kd.OnTransferOffer != nil {
		kd.OnTransferOffer(req)
	}
	return &bindings.TransferOfferResponse{}, nil
}
