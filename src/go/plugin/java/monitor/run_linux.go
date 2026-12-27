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
)

const (
	discoverOperation = "discover"
	attachOperation   = "attach"
	// The helper starts itself with this operation after dropping root.
	workerOperation = "worker"
)

const (
	helperDeadline  = 25 * time.Second
	requestDeadline = 5 * time.Second
)

// Run exposes only fixed operations. The worker entry has no elevated privileges.
func Run(args []string, input io.Reader, output io.Writer) error {
	if len(args) != 1 {
		return errors.New("expected discover or attach")
	}
	if args[0] == workerOperation {
		return runWorker(input)
	}
	if os.Getuid() != 0 || os.Geteuid() != 0 {
		return errors.New("nd-java-monitor requires ndsudo root execution")
	}
	switch args[0] {
	case discoverOperation:
		return runDiscover(input, output)
	case attachOperation:
		return runAttach(input, output)
	default:
		return errors.New("unsupported operation")
	}
}

func runDiscover(input io.Reader, output io.Writer) error {
	// Without the directory, nothing has been loaded since boot.
	if _, err := os.Lstat(markersDir); !os.IsNotExist(err) && checkTrusted(markersDir) != nil {
		return errors.New("cannot verify Java load history")
	}
	ctx, cancel := context.WithTimeout(context.Background(), helperDeadline)
	defer cancel()
	go cancelOnWithdrawal(bufio.NewReader(input), cancel)
	found, err := discover(ctx, procfs.Root, markersDir)
	if err != nil {
		return errors.New("cannot discover Java processes")
	}
	return json.NewEncoder(output).Encode(found)
}

func runAttach(input io.Reader, output io.Writer) error {
	reader := bufio.NewReaderSize(input, maxRequest)
	req, err := readRequestWithin(reader, requestDeadline)
	if err != nil {
		return errors.New("invalid attach request")
	}
	if err := validateRequest(req); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, helperDeadline)
	defer cancel()
	go cancelOnWithdrawal(reader, cancel)
	return json.NewEncoder(output).Encode(attach(ctx, req))
}
