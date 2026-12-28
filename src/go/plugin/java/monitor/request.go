// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// maxRequest fits the largest process identity and the longest JAR file name with
// all characters escaped.
const maxRequest = 2048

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
	if req.Version != protocol.Version || req.PID <= 0 || req.StartTime == 0 || req.UID == 0 || req.GID == 0 ||
		!jvm.ValidJAR(req.JAR) {
		return errors.New("invalid attach request")
	}
	return nil
}
