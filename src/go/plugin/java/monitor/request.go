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

func readRequestWithin(input *bufio.Reader, timeout time.Duration) (protocol.Request, error) {
	type reading struct {
		req protocol.Request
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
		return protocol.Request{}, errors.New("attach input deadline exceeded")
	}
}

// readRequest reads one line holding exactly one JSON object. The reader buffer
// must hold maxRequest bytes.
func readRequest(input *bufio.Reader) (protocol.Request, error) {
	line, err := input.ReadSlice('\n')
	if err != nil || len(line) > maxRequest {
		return protocol.Request{}, errors.New("incomplete or oversized request")
	}
	d := json.NewDecoder(bytes.NewReader(line))
	d.DisallowUnknownFields()
	var req protocol.Request
	if err := d.Decode(&req); err != nil {
		return protocol.Request{}, err
	}
	if d.Decode(new(any)) != io.EOF {
		return protocol.Request{}, errors.New("trailing request data")
	}
	return req, nil
}

func validateRequest(req protocol.Request) error {
	if req.Version != protocol.Version || req.PID <= 0 || req.StartTime == 0 || req.UID == 0 || req.GID == 0 ||
		!jvm.ValidJAR(req.JAR) {
		return errors.New("invalid request")
	}
	return nil
}
