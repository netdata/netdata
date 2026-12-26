// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"bufio"
	"bytes"
	"context"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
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
	token, err := hex.DecodeString(req.Token)
	if req.Version != protocol.Version || req.PID <= 0 || req.StartTime == 0 || req.Port != protocol.Port ||
		req.UID == 0 || req.GID == 0 || len(req.BootID) != 36 || req.Application == "" || req.Application != displayName(req.Application) ||
		err != nil || len(token) != 32 {
		return errors.New("invalid attach request")
	}
	block, rest := pem.Decode([]byte(req.Certificate))
	if block == nil || block.Type != "CERTIFICATE" || len(rest) != 0 {
		return errors.New("invalid receiver certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil || cert.VerifyHostname("127.0.0.1") != nil || cert.CheckSignatureFrom(cert) != nil {
		return errors.New("expected a self-signed loopback certificate")
	}
	return nil
}

func result(status, detail string) protocol.AttachResult {
	return protocol.AttachResult{Status: status, Detail: detail}
}

// Require separate grants for contacting the JVM and for loading the agent.
// A worker may only return a fixed status, never arbitrary target-controlled text.
func exchange(input io.Writer, output io.Reader, grant func(bool) error) protocol.AttachResult {
	scanner := bufio.NewScanner(io.LimitReader(output, 256))
	for _, stage := range []string{"CONTACT", "LOAD"} {
		if !scanner.Scan() {
			return result(protocol.Blocked, "Worker stopped before loading")
		}
		if scanner.Text() != stage {
			switch scanner.Text() {
			case "STACK":
				return result(protocol.Blocked, "Unsupported Spring Boot, Tomcat or HikariCP application")
			case "CONFIG":
				return result(protocol.Blocked, "Existing instrumentation or conflicting telemetry configuration")
			case "JDK":
				return result(protocol.Blocked, "Unsupported JVM version or vendor")
			default:
				return result(protocol.Blocked, "JVM or instrumentation unavailable")
			}
		}
		if err := grant(stage == "LOAD"); err != nil {
			return result(protocol.Blocked, err.Error())
		}
		if _, err := fmt.Fprintln(input, stage); err != nil {
			if stage == "CONTACT" {
				return result(protocol.Blocked, "Worker stopped before loading")
			}
			return result(protocol.Unknown, "Load handoff interrupted, no automatic retry")
		}
	}
	if scanner.Scan() && scanner.Text() == "ACK" {
		return result(protocol.Attached, "Agent load acknowledged")
	}
	return result(protocol.Unknown, "Agent load outcome unknown, no automatic retry")
}
