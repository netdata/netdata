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

	"golang.org/x/sys/unix"
)

const (
	attachOperation = "attach"
	// The helper starts itself with this operation after dropping root.
	workerOperation = "worker"
)

const (
	helperDeadline  = 25 * time.Second
	requestDeadline = 5 * time.Second
)

// Run exposes only the attach operation. The worker entry has no elevated privileges.
func Run(args []string, input io.Reader, output io.Writer) error {
	if len(args) != 1 {
		return errors.New("expected attach")
	}
	if args[0] == workerOperation {
		return runWorker(input)
	}
	if os.Getuid() != 0 || os.Geteuid() != 0 {
		return errors.New("nd-java-monitor requires ndsudo root execution")
	}
	if args[0] != attachOperation {
		return errors.New("unsupported operation")
	}
	return runAttach(input, output)
}

func runAttach(input io.Reader, output io.Writer) error {
	// The caller's umask must not hide the marker directory from java.plugin.
	unix.Umask(0022)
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
