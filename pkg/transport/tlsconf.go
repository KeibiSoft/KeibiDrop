// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

// ABOUTME: serverTLSConfig and clientTLSConfig build the throwaway self-signed TLS
// ABOUTME: config QUIC requires at the protocol level; real security is layered on top.

package transport

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"math/big"
)

// alpnGRPCQUIC is the ALPN token both ends must agree on.
const alpnGRPCQUIC = "kd-grpc-quic"

// serverTLSConfig returns a throwaway self-signed cert. QUIC requires TLS 1.3;
// peer auth and confidentiality are the SecureConn layer, not this cert. The
// key is ECDSA P-256: Network.framework's QUIC client refuses Ed25519.
func serverTLSConfig() *tls.Config {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	tmpl := x509.Certificate{SerialNumber: big.NewInt(1)}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		panic(err)
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS13, // QUIC negotiates nothing older; stated for scanners.
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: priv}},
		NextProtos:   []string{alpnGRPCQUIC},
	}
}

func clientTLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion:         tls.VersionTLS13,
		InsecureSkipVerify: true, // #nosec G402 -- throwaway QUIC cert, auth is the SecureConn layer
		NextProtos:         []string{alpnGRPCQUIC},
	}
}
