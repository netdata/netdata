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

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// One helper request fits a process identity, a 256-bit token and a single
// PEM-encoded loopback certificate. EOF after the newline cancels the request.
const maxRequest = 4096

// Only one request is legal. Either a closed pipe or any further input
// ends the pending activation, including when the client crashes.
func cancelOnEOF(input *bufio.Reader, cancel context.CancelFunc) {
	_, _ = input.ReadByte()
	cancel()
}

func decodeWithTimeout(input *bufio.Reader, value any, timeout time.Duration) error {
	done := make(chan error, 1)
	go func() { done <- decode(input, value) }()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		return errors.New("attach input deadline exceeded")
	}
}

func decode(input *bufio.Reader, value any) error {
	line, err := input.ReadSlice('\n')
	if err != nil || len(line) > maxRequest {
		return errors.New("incomplete or oversized request")
	}
	d := json.NewDecoder(bytes.NewReader(line))
	d.DisallowUnknownFields()
	if err := d.Decode(value); err != nil {
		return err
	}
	if d.Decode(new(any)) != io.EOF {
		return errors.New("trailing request data")
	}
	return nil
}

func validateRequest(req protocol.AttachRequest) error {
	if req.Version != protocol.Version || req.PID <= 0 || req.StartTime == 0 || req.Port != protocol.ReceiverPort ||
		req.UID == 0 || req.GID == 0 || len(req.BootID) != 36 || req.Application == "" || req.Application != displayName(req.Application) ||
		!protocol.ValidToken(req.Token) {
		return errors.New("invalid attach request")
	}
	block, rest := pem.Decode([]byte(req.Certificate))
	if block == nil || block.Type != "CERTIFICATE" || len(rest) != 0 {
		return errors.New("invalid receiver certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil || cert.VerifyHostname(protocol.ReceiverHost) != nil || cert.CheckSignatureFrom(cert) != nil {
		return errors.New("expected a self-signed loopback certificate")
	}
	return nil
}
