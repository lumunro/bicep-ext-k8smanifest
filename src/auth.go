// Copyright 2026 lumunro
// SPDX-License-Identifier: MIT

// Authenticated extension host bootstrap (Bicep >= 0.50, Azure/bicep#20586).
//
// Bicep launches a local extension with its stdin redirected, writes one
// bootstrap frame, then closes stdin:
//
//   16-byte big-endian header: version (1), server length, client length,
//   key-name length; then the server identity as a password-less PKCS#12
//   (cert + private key), then the client identity as a DER certificate
//   (public only), then the key name (empty on Linux/macOS), then EOF.
//
// The extension must then serve gRPC over mutually authenticated TLS on
// the unix socket and accept only the pinned client certificate. The
// protocol mirrors Bicep.Local.Rpc.LocalExtensionAuthentication.

package main

import (
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"

	"golang.org/x/crypto/pkcs12"
)

const (
	bootstrapVersion      = 1
	maxBootstrapCertBytes = 16 * 1024
	maxBootstrapKeyName   = 256
)

// errNoBootstrap marks an empty stdin: no frame was written at all.
// Launchers that give the extension an empty pipe (e.g. CI runners
// running pre-0.50 Bicep, which sends no bootstrap) look exactly
// like that, so it means plaintext, not a corrupt frame.
var errNoBootstrap = errors.New("no authentication bootstrap on stdin")

// readBootstrap parses one bootstrap frame from r and returns a TLS
// config for the authenticated server socket. It requires EOF after
// the frame: Bicep closes stdin once the frame is written, and any
// trailing data means the frame was not what Bicep sent.
func readBootstrap(r io.Reader) (*tls.Config, error) {
	serverBytes, clientBytes, err := readBootstrapFrame(r)
	if err != nil {
		return nil, err
	}

	serverCert, err := decodeServerCertificate(serverBytes)
	if err != nil {
		return nil, err
	}

	return serverTLSConfig(serverCert, clientBytes)
}

func readBootstrapFrame(r io.Reader) (serverBytes, clientBytes []byte, err error) {
	var header [16]byte

	if _, err := io.ReadFull(r, header[:]); err != nil {
		// io.ReadFull returns io.EOF only when no bytes were read at
		// all: an empty stdin is the no-bootstrap case, while a
		// partial header is a corrupt frame and stays an error.
		if errors.Is(err, io.EOF) {
			return nil, nil, errNoBootstrap
		}

		return nil, nil, fmt.Errorf("reading bootstrap header: %w", err)
	}

	version := binary.BigEndian.Uint32(header[0:4])
	serverLen := binary.BigEndian.Uint32(header[4:8])
	clientLen := binary.BigEndian.Uint32(header[8:12])
	keyNameLen := binary.BigEndian.Uint32(header[12:16])

	if version != bootstrapVersion {
		return nil, nil, fmt.Errorf("unsupported bootstrap version %d", version)
	}

	if serverLen == 0 || serverLen > maxBootstrapCertBytes {
		return nil, nil, fmt.Errorf("invalid server identity length %d", serverLen)
	}

	if clientLen == 0 || clientLen > maxBootstrapCertBytes {
		return nil, nil, fmt.Errorf("invalid client certificate length %d", clientLen)
	}

	if keyNameLen != 0 {
		return nil, nil, fmt.Errorf("key-name bootstrap is Windows-only, got %d bytes", keyNameLen)
	}

	serverBytes = make([]byte, serverLen)

	if _, err := io.ReadFull(r, serverBytes); err != nil {
		return nil, nil, fmt.Errorf("reading server identity: %w", err)
	}

	clientBytes = make([]byte, clientLen)

	if _, err := io.ReadFull(r, clientBytes); err != nil {
		return nil, nil, fmt.Errorf("reading client certificate: %w", err)
	}

	if _, err := r.Read(make([]byte, 1)); err != io.EOF {
		if err == nil {
			return nil, nil, errors.New("unexpected data after bootstrap frame")
		}

		return nil, nil, fmt.Errorf("waiting for bootstrap EOF: %w", err)
	}

	return serverBytes, clientBytes, nil
}

func decodeServerCertificate(pfx []byte) (tls.Certificate, error) {
	key, cert, err := pkcs12.Decode(pfx, "")
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("decoding server PKCS#12 identity: %w", err)
	}

	if cert == nil {
		return tls.Certificate{}, errors.New("server PKCS#12 identity has no certificate")
	}

	// Bicep's server identity is self-signed, so the leaf is the chain.
	return tls.Certificate{
		Certificate: [][]byte{cert.Raw},
		PrivateKey:  key,
		Leaf:        cert,
	}, nil
}

func serverTLSConfig(serverCert tls.Certificate, clientBytes []byte) (*tls.Config, error) {
	clientCert, err := x509.ParseCertificate(clientBytes)
	if err != nil {
		return nil, fmt.Errorf("parsing pinned client certificate: %w", err)
	}

	pool := x509.NewCertPool()
	pool.AddCert(clientCert)

	return &tls.Config{
		Certificates:           []tls.Certificate{serverCert},
		ClientAuth:             tls.RequireAndVerifyClientCert,
		ClientCAs:              pool,
		SessionTicketsDisabled: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			// RequireAndVerifyClientCert checks the chain against
			// ClientCAs, but Bicep pins the exact certificate:
			// reject any other leaf, even a self-signed one.
			if len(state.PeerCertificates) != 1 {
				return fmt.Errorf("expected exactly one client certificate, got %d", len(state.PeerCertificates))
			}

			if subtle.ConstantTimeCompare(state.PeerCertificates[0].Raw, clientBytes) != 1 {
				return errors.New("client certificate does not match the pinned bootstrap certificate")
			}

			return nil
		},
	}, nil
}

// bootstrapFromStdin reads the authentication bootstrap Bicep wrote to
// stdin. When stdin is a terminal (manual/debug launch) or carries no
// bootstrap at all (pre-0.50 Bicep, CI runners with an empty stdin
// pipe), there is nothing to authenticate with, so plaintext serving
// is kept for those cases.
func bootstrapFromStdin() (*tls.Config, error) {
	info, err := os.Stdin.Stat()
	if err == nil && info.Mode()&os.ModeCharDevice != 0 {
		return nil, nil
	}

	cfg, err := readBootstrap(os.Stdin)
	if errors.Is(err, errNoBootstrap) {
		return nil, nil
	}

	return cfg, err
}
