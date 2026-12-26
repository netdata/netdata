// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

const helperDeadline = 25 * time.Second

// Run exposes only fixed operations. The worker entry has no elevated privileges.
func Run(args []string, input io.Reader, output io.Writer) error {
	if len(args) != 1 {
		return errors.New("expected discover or attach")
	}
	if args[0] == "worker" {
		return runWorker(input)
	}
	if os.Getuid() != 0 || os.Geteuid() != 0 {
		return errors.New("nd-java-monitor requires ndsudo root execution")
	}
	switch args[0] {
	case "discover":
		if _, err := os.Lstat(attemptsDir); !os.IsNotExist(err) && trusted(attemptsDir) != nil {
			return errors.New("cannot verify Java load history")
		}
		ctx, cancel := context.WithTimeout(context.Background(), helperDeadline)
		defer cancel()
		go cancelOnEOF(bufio.NewReader(input), cancel)
		found, err := discover(ctx, procfs.Root, attemptsDir)
		if err != nil {
			return errors.New("cannot discover Java processes")
		}
		return json.NewEncoder(output).Encode(found)
	case "attach":
		var req protocol.AttachRequest
		reader := bufio.NewReaderSize(input, maxRequest)
		if err := decodeWithTimeout(reader, &req, 5*time.Second); err != nil {
			return errors.New("invalid attach request")
		}
		if err := validateRequest(req); err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
		defer stop()
		ctx, cancel := context.WithTimeout(ctx, helperDeadline)
		defer cancel()
		go cancelOnEOF(reader, cancel)
		r := attach(ctx, req)
		return json.NewEncoder(output).Encode(r)
	default:
		return errors.New("unsupported operation")
	}
}
