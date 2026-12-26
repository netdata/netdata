// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
	"github.com/stretchr/testify/require"
)

func testRequest(t *testing.T) protocol.AttachRequest {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	cert := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		BasicConstraintsValid: true,
		IsCA:                  true,
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	require.NoError(t, err)
	return protocol.AttachRequest{
		Version:     protocol.Version,
		PID:         42,
		StartTime:   1,
		UID:         1001,
		GID:         1002,
		BootID:      "11111111-1111-1111-1111-111111111111",
		Application: "orders.jar",
		Token:       strings.Repeat("ab", 32),
		Port:        protocol.ReceiverPort,
		Certificate: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
	}
}

func TestAttachRequest(t *testing.T) {
	req := testRequest(t)
	input := new(bytes.Buffer)
	require.NoError(t, json.NewEncoder(input).Encode(req))
	var got protocol.AttachRequest
	require.NoError(t, decode(bufio.NewReaderSize(input, maxRequest), &got))
	require.Equal(t, req, got)
	require.NoError(t, validateRequest(got))
	for name, change := range map[string]func(*protocol.AttachRequest){
		"version":     func(r *protocol.AttachRequest) { r.Version++ },
		"port":        func(r *protocol.AttachRequest) { r.Port++ },
		"uid":         func(r *protocol.AttachRequest) { r.UID = 0 },
		"gid":         func(r *protocol.AttachRequest) { r.GID = 0 },
		"token":       func(r *protocol.AttachRequest) { r.Token = "x;otel.javaagent.extensions=/bad" },
		"name":        func(r *protocol.AttachRequest) { r.Application = "orders\notel.traces.exporter=otlp" },
		"certificate": func(r *protocol.AttachRequest) { r.Certificate += "\nother" },
	} {
		t.Run(name, func(t *testing.T) {
			bad := req
			change(&bad)
			require.Error(t, validateRequest(bad))
		})
	}
}

func TestAttachFraming(t *testing.T) {
	for name, frame := range map[string]string{
		"unknown field":   "{\"path\":\"/bad\"}\n",
		"multiple values": "{} {}\n",
		"missing newline": "{}",
		"too large":       "{}" + strings.Repeat(" ", maxRequest-2) + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			require.Error(t, decode(bufio.NewReaderSize(strings.NewReader(frame), maxRequest), new(protocol.AttachRequest)))
		})
	}
	frame := "{}" + strings.Repeat(" ", maxRequest-3) + "\n"
	require.NoError(t, decode(bufio.NewReaderSize(strings.NewReader(frame), maxRequest), new(protocol.AttachRequest)))
}

func TestAttachInputDeadline(t *testing.T) {
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	defer reader.Close()
	defer writer.Close()
	var req protocol.AttachRequest
	started := time.Now()
	require.Error(t, decodeWithTimeout(bufio.NewReaderSize(reader, maxRequest), &req, 50*time.Millisecond))
	require.Less(t, time.Since(started), time.Second)
}

func TestCancellationPipe(t *testing.T) {
	for _, test := range []string{"EOF", "extra input"} {
		t.Run(test, func(t *testing.T) {
			r, w, err := os.Pipe()
			require.NoError(t, err)
			defer r.Close()
			defer w.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			require.NoError(t, json.NewEncoder(w).Encode(testRequest(t)))
			reader := bufio.NewReaderSize(r, maxRequest)
			require.NoError(t, decodeWithTimeout(reader, new(protocol.AttachRequest), time.Second))
			go cancelOnEOF(reader, cancel)
			require.NoError(t, ctx.Err())
			if test == "EOF" {
				require.NoError(t, w.Close())
			} else {
				_, err = w.WriteString("second")
				require.NoError(t, err)
			}
			select {
			case <-ctx.Done():
				require.ErrorIs(t, ctx.Err(), context.Canceled)
			case <-time.After(time.Second):
				t.Fatal("pending attachment did not cancel")
			}
		})
	}
}
