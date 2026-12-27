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

const maxResponseSize = 4096

// attachWithHelper runs nd-java-monitor through ndsudo.
func attachWithHelper(ctx context.Context, req protocol.AttachRequest) protocol.AttachResult {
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

// callHelper exchanges JSON with the helper over pipes. ndsudo's caller cannot
// reliably signal root. Closing the pipe is what stops the helper.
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
	// The pipe stays open after the request, because EOF withdraws it.
	written := make(chan error, 1)
	go func() { written <- json.NewEncoder(inputWriter).Encode(request) }()
	var data []byte
	decoded := make(chan error, 1)
	go func() {
		var err error
		data, err = io.ReadAll(io.LimitReader(output, maxResponseSize+1))
		decoded <- err
	}()
	waited := make(chan error, 1)
	go func() { waited <- process.Wait() }()
	for _, done := range []<-chan error{written, decoded, waited} {
		select {
		case err := <-done:
			if err != nil {
				return fmt.Errorf("%s failed: %w", command, err)
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if len(data) > maxResponseSize {
		return fmt.Errorf("oversized Java helper response")
	}
	return json.Unmarshal(data, response)
}
