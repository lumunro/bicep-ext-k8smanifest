// Copyright 2026 lumunro
// SPDX-License-Identifier: MIT

package main

import (
	"bicep-ext-k8smanifest/bicep.azure.com/protos/extension"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
)

func newTestKeyAndTemplate(cn string, eku x509.ExtKeyUsage) (*ecdsa.PrivateKey, *x509.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("generate key: %w", err)
	}

	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{eku},
		BasicConstraintsValid: true,
	}

	return key, tmpl, nil
}

func makeTestCert(t *testing.T, cn string, eku x509.ExtKeyUsage) (*ecdsa.PrivateKey, *x509.Certificate) {
	t.Helper()

	key, tmpl, err := newTestKeyAndTemplate(cn, eku)
	if err != nil {
		t.Fatalf("generate key and template: %v", err)
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}

	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse certificate: %v", err)
	}

	return key, cert
}

// encodePFX writes a password-less PKCS#12 for the server identity
// using openssl, the same shape Bicep's bootstrap sends on Unix.
func encodePFX(t *testing.T, key *ecdsa.PrivateKey, cert *x509.Certificate) []byte {
	t.Helper()

	if _, err := exec.LookPath("openssl"); err != nil {
		t.Skip("openssl not on PATH")
	}

	dir := t.TempDir()
	keyPEM := filepath.Join(dir, "key.pem")
	certPEM := filepath.Join(dir, "cert.pem")
	pfxPath := filepath.Join(dir, "server.pfx")

	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}

	if err := os.WriteFile(keyPEM, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}

	if err := os.WriteFile(certPEM, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}), 0o600); err != nil {
		t.Fatalf("write cert: %v", err)
	}

	// SHA-1 MAC/digest: x/crypto/pkcs12 decodes SHA-1 PFX only, the
	// same shape .NET's password-less Pfx export produces.
	cmd := exec.CommandContext(context.Background(), "openssl", "pkcs12", "-export", "-legacy", "-out", pfxPath, "-inkey", keyPEM, "-in", certPEM, "-passout", "pass:", "-macalg", "sha1") //nolint:gosec // test-only, args are fixed temp paths

	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("openssl pkcs12: %v\n%s", err, out)
	}

	pfx, err := os.ReadFile(pfxPath) //nolint:gosec // fixed temp dir
	if err != nil {
		t.Fatalf("read pfx: %v", err)
	}

	return pfx
}

func bootstrapFrame(serverPFX, clientDER []byte, version, keyNameLen uint32) []byte {
	var header [16]byte
	binary.BigEndian.PutUint32(header[0:4], version)
	binary.BigEndian.PutUint32(header[4:8], uint32(len(serverPFX)))  //nolint:gosec // test certs are far below 2^31
	binary.BigEndian.PutUint32(header[8:12], uint32(len(clientDER))) //nolint:gosec // test certs are far below 2^31
	binary.BigEndian.PutUint32(header[12:16], keyNameLen)

	return bytes.Join([][]byte{header[:], serverPFX, clientDER}, nil)
}

func TestReadBootstrap(t *testing.T) {
	t.Parallel()
	serverKey, serverCert := makeTestCert(t, "Bicep local extension", x509.ExtKeyUsageServerAuth)
	_, clientCert := makeTestCert(t, "Bicep local client", x509.ExtKeyUsageClientAuth)
	pfx := encodePFX(t, serverKey, serverCert)

	cfg, err := readBootstrap(bytes.NewReader(bootstrapFrame(pfx, clientCert.Raw, bootstrapVersion, 0)))
	if err != nil {
		t.Fatalf("readBootstrap: %v", err)
	}

	if len(cfg.Certificates) != 1 || cfg.Certificates[0].PrivateKey == nil {
		t.Fatal("expected one server certificate with a private key")
	}

	if cfg.ClientAuth != tls.RequireAndVerifyClientCert {
		t.Fatalf("ClientAuth = %v, want RequireAndVerifyClientCert", cfg.ClientAuth)
	}
}

// TestReadBootstrapEmptyStdin: an empty stdin (a CI runner's pipe to a
// pre-0.50 Bicep, which sends no bootstrap) is the no-bootstrap case,
// not a corrupt frame — bootstrapFromStdin maps errNoBootstrap to
// plaintext serving. A partial header must still error.
func TestReadBootstrapEmptyStdin(t *testing.T) {
	t.Parallel()

	if _, err := readBootstrap(bytes.NewReader(nil)); !errors.Is(err, errNoBootstrap) {
		t.Errorf("empty stdin: err = %v, want errNoBootstrap", err)
	}

	if _, err := readBootstrap(bytes.NewReader([]byte{1, 2, 3})); errors.Is(err, errNoBootstrap) {
		t.Error("partial header must not be treated as no-bootstrap")
	}
}

func TestReadBootstrapRejects(t *testing.T) {
	t.Parallel()
	serverKey, serverCert := makeTestCert(t, "Bicep local extension", x509.ExtKeyUsageServerAuth)
	_, clientCert := makeTestCert(t, "Bicep local client", x509.ExtKeyUsageClientAuth)
	pfx := encodePFX(t, serverKey, serverCert)

	cases := map[string][]byte{
		"bad version":      bootstrapFrame(pfx, clientCert.Raw, 99, 0),
		"key name on Unix": bootstrapFrame(pfx, clientCert.Raw, bootstrapVersion, 12),
		"trailing data":    append(bootstrapFrame(pfx, clientCert.Raw, bootstrapVersion, 0), 0x00),
		"not a pfx":        bootstrapFrame([]byte("not a pfx"), clientCert.Raw, bootstrapVersion, 0),
		"truncated":        bootstrapFrame(pfx, clientCert.Raw, bootstrapVersion, 0)[:20],
	}

	for name, frame := range cases {
		if _, err := readBootstrap(bytes.NewReader(frame)); err == nil {
			t.Errorf("%s: expected error, got nil", name)
		}
	}
}

func listenTestSocket(t *testing.T) (net.Listener, string, error) {
	t.Helper()

	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", filepath.Join(t.TempDir(), "ext.sock"))
	if err != nil {
		return nil, "", fmt.Errorf("listen: %w", err)
	}

	return listener, listener.Addr().String(), nil
}

func TestMTLSServerPinsClientCertificate(t *testing.T) {
	t.Parallel()
	serverKey, serverCert := makeTestCert(t, "Bicep local extension", x509.ExtKeyUsageServerAuth)
	clientKey, clientCert := makeTestCert(t, "Bicep local client", x509.ExtKeyUsageClientAuth)
	_, otherCert := makeTestCert(t, "Bicep local client", x509.ExtKeyUsageClientAuth)
	otherKey, _ := makeTestCert(t, "other", x509.ExtKeyUsageClientAuth)

	cfg, err := readBootstrap(bytes.NewReader(bootstrapFrame(
		encodePFX(t, serverKey, serverCert), clientCert.Raw, bootstrapVersion, 0)))
	if err != nil {
		t.Fatalf("readBootstrap: %v", err)
	}

	listener, sock, err := listenTestSocket(t)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	serveErr := make(chan error, 1)
	go func() { serveErr <- serve(listener, cfg) }()

	defer func() {
		_ = listener.Close()

		var serveDone error
		select {
		case serveDone = <-serveErr:
		case <-time.After(2 * time.Second):
		}

		_ = serveDone // serve's return value is not the assertion under test
	}()

	pingWith := func(client *tls.Certificate) error {
		tlsCfg := &tls.Config{
			InsecureSkipVerify: true, //nolint:gosec // test server cert is self-signed; pinning is under test
			Certificates: func() []tls.Certificate {
				if client == nil {
					return nil
				}

				return []tls.Certificate{*client}
			}(),
		}

		conn, err := grpc.NewClient("unix://"+sock, grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)))
		if err != nil {
			return err
		}

		defer func() { _ = conn.Close() }()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)

		defer cancel()

		_, err = extension.NewBicepExtensionClient(conn).Ping(ctx, &extension.Empty{})

		return err
	}

	good := &tls.Certificate{Certificate: [][]byte{clientCert.Raw}, PrivateKey: clientKey, Leaf: clientCert}

	if err := pingWith(good); err != nil {
		t.Fatalf("Ping with pinned client certificate: %v", err)
	}

	if err := pingWith(nil); err == nil {
		t.Error("Ping without a client certificate succeeded")
	}

	wrong := &tls.Certificate{Certificate: [][]byte{otherCert.Raw}, PrivateKey: otherKey, Leaf: otherCert}

	if err := pingWith(wrong); err == nil {
		t.Error("Ping with a different client certificate succeeded")
	}

	if _, err := grpc.NewClient("unix://"+sock, grpc.WithTransportCredentials(insecure.NewCredentials())); err != nil {
		t.Fatalf("plaintext dial should fail at Ping, not at NewClient: %v", err)
	}
}
