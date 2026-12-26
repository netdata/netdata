// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// The native supervisor owns a shorter deadline and reaps the same-UID child.
const helperTimeout = 35 * time.Second

// helper performs the operations that need root.
type helper interface {
	discover(context.Context) ([]protocol.Process, error)
	attach(context.Context, protocol.AttachRequest) protocol.AttachResult
}

// nativeHelper runs nd-java-monitor through ndsudo.
type nativeHelper struct{}

func (nativeHelper) discover(ctx context.Context) ([]protocol.Process, error) {
	var response protocol.Discovery
	err := callHelper(ctx, protocol.DiscoverCommand, nil, &response)
	if err == nil && response.Version != protocol.DiscoveryVersion {
		return nil, fmt.Errorf("incompatible Java helper protocol")
	}
	return response.Processes, err
}

func (nativeHelper) attach(ctx context.Context, req protocol.AttachRequest) protocol.AttachResult {
	var response protocol.AttachResult
	if err := callHelper(ctx, protocol.AttachCommand, req, &response); err != nil {
		return protocol.AttachResult{
			Status: protocol.Unknown,
			Detail: "Attachment could not be acknowledged; no automatic retry for this process",
		}
	}
	if !protocol.ValidOutcome(response.Status) {
		return protocol.AttachResult{
			Status: protocol.Unknown,
			Detail: "Invalid helper outcome; no automatic retry for this process",
		}
	}
	return response
}

// callHelper exchanges JSON with the helper over pipes, so no secret enters argv
// or logs. ndsudo's caller cannot reliably signal root. Closing the pipe is what
// stops the helper.
func callHelper(parent context.Context, command string, request, response any) error {
	ctx, cancel := context.WithTimeout(parent, helperTimeout)
	defer cancel()
	input, inputWriter, err := os.Pipe()
	if err != nil {
		return err
	}
	defer input.Close()
	defer inputWriter.Close()
	output, outputWriter, err := os.Pipe()
	if err != nil {
		return err
	}
	defer output.Close()
	defer outputWriter.Close()
	options := ndexec.ProcessOptions{
		Stdin:  input,
		Stdout: outputWriter,
		Stderr: os.Stderr,
	}
	process, err := ndexec.StartNDSudoProcess(ctx, options, command)
	if err != nil {
		return err
	}
	_ = input.Close()
	_ = outputWriter.Close()
	// EOF withdraws either operation. Discovery has no request body but
	// needs the same control pipe until the job stops or the helper exits.
	var waits []<-chan error
	if request != nil {
		written := make(chan error, 1)
		go func() { written <- json.NewEncoder(inputWriter).Encode(request) }()
		waits = append(waits, written)
	}
	var data []byte
	decoded := make(chan error, 1)
	go func() {
		var err error
		data, err = io.ReadAll(io.LimitReader(output, protocol.MaxResponseSize+1))
		decoded <- err
	}()
	waited := make(chan error, 1)
	go func() { waited <- process.Wait() }()
	for _, done := range append(waits, decoded, waited) {
		select {
		case err := <-done:
			if err != nil {
				return fmt.Errorf("%s failed: %w", command, err)
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if len(data) > protocol.MaxResponseSize {
		return fmt.Errorf("oversized Java helper response")
	}
	return json.Unmarshal(data, response)
}
