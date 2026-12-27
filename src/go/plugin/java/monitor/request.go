// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"bufio"
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// One request fits a process identity, a 256-bit token and a single
// PEM-encoded loopback certificate.
const maxRequest = 4096

// cancelOnWithdrawal waits for the caller to withdraw its request. Only one
// request is legal, so either a closed pipe or any further input withdraws it,
// including when the caller crashes.
func cancelOnWithdrawal(input *bufio.Reader, cancel context.CancelFunc) {
	_, _ = input.ReadByte()
	cancel()
}

func readRequestWithin(input *bufio.Reader, timeout time.Duration) (protocol.AttachRequest, error) {
	type reading struct {
		req protocol.AttachRequest
		err error
	}
	done := make(chan reading, 1)
	go func() {
		req, err := readRequest(input)
		done <- reading{req, err}
	}()
	select {
	case r := <-done:
		return r.req, r.err
	case <-time.After(timeout):
		return protocol.AttachRequest{}, errors.New("attach input deadline exceeded")
	}
}

// readRequest reads one line holding exactly one JSON object. The reader buffer
// must hold maxRequest bytes.
func readRequest(input *bufio.Reader) (protocol.AttachRequest, error) {
	line, err := input.ReadSlice('\n')
	if err != nil || len(line) > maxRequest {
		return protocol.AttachRequest{}, errors.New("incomplete or oversized request")
	}
	d := json.NewDecoder(bytes.NewReader(line))
	d.DisallowUnknownFields()
	var req protocol.AttachRequest
	if err := d.Decode(&req); err != nil {
		return protocol.AttachRequest{}, err
	}
	if d.Decode(new(any)) != io.EOF {
		return protocol.AttachRequest{}, errors.New("trailing request data")
	}
	return req, nil
}

func validateRequest(req protocol.AttachRequest) error {
	if req.Version != protocol.Version || req.Port != protocol.ReceiverPort ||
		req.PID <= 0 || req.StartTime == 0 || len(req.BootID) != procfs.BootIDLength ||
		req.UID == 0 || req.GID == 0 ||
		req.Application == "" || req.Application != displayName(req.Application) ||
		!protocol.ValidToken(req.Token) {
		return errors.New("invalid attach request")
	}
	return validateCertificate(req.Certificate)
}

func validateCertificate(certificate string) error {
	block, rest := pem.Decode([]byte(certificate))
	if block == nil || block.Type != "CERTIFICATE" || len(rest) != 0 {
		return errors.New("invalid receiver certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil || cert.VerifyHostname(protocol.ReceiverHost) != nil || cert.CheckSignatureFrom(cert) != nil {
		return errors.New("expected a self-signed loopback certificate")
	}
	return nil
}
