// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"bufio"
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

const testBootID = "11111111-1111-1111-1111-111111111111"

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
		BootID:      testBootID,
		Application: "orders.jar",
		Token:       strings.Repeat("ab", 32),
		Port:        protocol.ReceiverPort,
		Certificate: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
	}
}

func TestReadRequest(t *testing.T) {
	req := testRequest(t)
	encoded, err := json.Marshal(req)
	require.NoError(t, err)
	tests := map[string]struct {
		frame   string
		want    protocol.AttachRequest
		wantErr bool
	}{
		"complete":        {frame: string(encoded) + "\n", want: req},
		"largest":         {frame: "{}" + strings.Repeat(" ", maxRequest-3) + "\n"},
		"too large":       {frame: "{}" + strings.Repeat(" ", maxRequest-2) + "\n", wantErr: true},
		"unknown field":   {frame: "{\"path\":\"/bad\"}\n", wantErr: true},
		"multiple values": {frame: "{} {}\n", wantErr: true},
		"missing newline": {frame: "{}", wantErr: true},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := readRequest(bufio.NewReaderSize(strings.NewReader(test.frame), maxRequest))
			require.Equal(t, test.wantErr, err != nil, "%v", err)
			require.Equal(t, test.want, got)
		})
	}
}

func TestReadRequestWithinDeadline(t *testing.T) {
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	defer reader.Close()
	defer writer.Close()
	started := time.Now()
	_, err = readRequestWithin(bufio.NewReaderSize(reader, maxRequest), 50*time.Millisecond)
	require.EqualError(t, err, "attach input deadline exceeded")
	require.Less(t, time.Since(started), time.Second)
}

func TestValidateRequest(t *testing.T) {
	const invalid = "invalid attach request"
	tests := map[string]struct {
		change  func(*protocol.AttachRequest)
		wantErr string
	}{
		"valid":       {change: func(*protocol.AttachRequest) {}},
		"version":     {change: func(r *protocol.AttachRequest) { r.Version++ }, wantErr: invalid},
		"port":        {change: func(r *protocol.AttachRequest) { r.Port++ }, wantErr: invalid},
		"pid":         {change: func(r *protocol.AttachRequest) { r.PID = 0 }, wantErr: invalid},
		"start time":  {change: func(r *protocol.AttachRequest) { r.StartTime = 0 }, wantErr: invalid},
		"boot ID":     {change: func(r *protocol.AttachRequest) { r.BootID = "" }, wantErr: invalid},
		"uid":         {change: func(r *protocol.AttachRequest) { r.UID = 0 }, wantErr: invalid},
		"gid":         {change: func(r *protocol.AttachRequest) { r.GID = 0 }, wantErr: invalid},
		"token":       {change: func(r *protocol.AttachRequest) { r.Token = "x;otel.javaagent.extensions=/bad" }, wantErr: invalid},
		"name":        {change: func(r *protocol.AttachRequest) { r.Application = "orders\notel.traces.exporter=otlp" }, wantErr: invalid},
		"certificate": {change: func(r *protocol.AttachRequest) { r.Certificate += "\nother" }, wantErr: "invalid receiver certificate"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			req := testRequest(t)
			test.change(&req)
			err := validateRequest(req)
			if test.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, test.wantErr)
		})
	}
}

func TestCancelOnWithdrawal(t *testing.T) {
	tests := map[string]struct {
		withdraw func(*os.File) error
	}{
		"closed pipe": {withdraw: (*os.File).Close},
		"further input": {withdraw: func(w *os.File) error {
			_, err := w.WriteString("second")
			return err
		}},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			r, w, err := os.Pipe()
			require.NoError(t, err)
			defer r.Close()
			defer w.Close()
			require.NoError(t, json.NewEncoder(w).Encode(testRequest(t)))
			reader := bufio.NewReaderSize(r, maxRequest)
			_, err = readRequestWithin(reader, time.Second)
			require.NoError(t, err)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go cancelOnWithdrawal(reader, cancel)
			require.NoError(t, ctx.Err())
			require.NoError(t, test.withdraw(w))
			select {
			case <-ctx.Done():
				require.ErrorIs(t, ctx.Err(), context.Canceled)
			case <-time.After(time.Second):
				t.Fatal("pending attachment did not cancel")
			}
		})
	}
}
