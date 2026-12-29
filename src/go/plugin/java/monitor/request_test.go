// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"bufio"
	"context"
	"encoding/json"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakeproc"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

func testRequest() protocol.Request {
	return protocol.Request{
		Version:   protocol.Version,
		PID:       fakeproc.PID,
		StartTime: 12345,
		UID:       1001,
		GID:       1002,
		JAR:       "orders.jar",
	}
}

func TestReadRequest(t *testing.T) {
	req := testRequest()
	encoded, err := json.Marshal(req)
	require.NoError(t, err)
	largest := protocol.Request{
		Version:   math.MaxInt,
		PID:       math.MaxInt,
		StartTime: math.MaxUint64,
		UID:       math.MaxUint32,
		GID:       math.MaxUint32,
		JAR:       strings.Repeat("<", 251) + ".jar",
		Running:   true,
	}
	encodedLargest, err := json.Marshal(largest)
	require.NoError(t, err)
	tests := map[string]struct {
		frame   string
		want    protocol.Request
		wantErr bool
	}{
		"complete":        {frame: string(encoded) + "\n", want: req},
		"largest process": {frame: string(encodedLargest) + "\n", want: largest},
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
	const invalid = "invalid request"
	tests := map[string]struct {
		change  func(*protocol.Request)
		wantErr string
	}{
		"valid":      {change: func(*protocol.Request) {}},
		"version":    {change: func(r *protocol.Request) { r.Version++ }, wantErr: invalid},
		"pid":        {change: func(r *protocol.Request) { r.PID = 0 }, wantErr: invalid},
		"start time": {change: func(r *protocol.Request) { r.StartTime = 0 }, wantErr: invalid},
		"uid":        {change: func(r *protocol.Request) { r.UID = 0 }, wantErr: invalid},
		"gid":        {change: func(r *protocol.Request) { r.GID = 0 }, wantErr: invalid},
		"JAR":        {change: func(r *protocol.Request) { r.JAR = "orders\nbilling.jar" }, wantErr: invalid},
		"no JAR":     {change: func(r *protocol.Request) { r.JAR = "" }, wantErr: invalid},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			req := testRequest()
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
			require.NoError(t, json.NewEncoder(w).Encode(testRequest()))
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
