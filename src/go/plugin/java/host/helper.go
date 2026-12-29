// SPDX-License-Identifier: GPL-3.0-or-later

package host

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

func attachWithHelper(ctx context.Context, req protocol.Request) protocol.Result {
	return askHelper(ctx, protocol.AttachCommand, req,
		"Attachment could not be acknowledged; no automatic retry for this process. "+
			"If no data comes, restart the application.")
}

func checkWithHelper(ctx context.Context, req protocol.Request) protocol.Result {
	return askHelper(ctx, protocol.CheckCommand, req,
		"Netdata could not check the application. Restart the job to repeat the check.")
}

// askHelper runs nd-java-monitor through ndsudo. Without a valid answer the outcome
// is unknown.
func askHelper(ctx context.Context, command string, req protocol.Request, noAnswer string) protocol.Result {
	var response protocol.Result
	if err := callHelper(ctx, command, req, &response); err != nil || !protocol.ValidOutcome(command, response.Status) {
		return protocol.Result{
			Status: protocol.Unknown,
			Detail: noAnswer,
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
