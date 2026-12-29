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
	"golang.org/x/sys/unix"
)

const (
	attachOperation = "attach"
	checkOperation  = "check"
	// The helper starts itself with these operations after dropping root.
	attachWorkerOperation = "attach-worker"
	checkWorkerOperation  = "check-worker"
)

const (
	helperDeadline  = 25 * time.Second
	requestDeadline = 5 * time.Second
)

// Run exposes only the operations attach and check. The workers have no elevated privileges.
func Run(args []string, input io.Reader, output io.Writer) error {
	if len(args) != 1 {
		return errors.New("expected attach or check")
	}
	switch args[0] {
	case attachWorkerOperation:
		return runAttachWorker(input, output)
	case checkWorkerOperation:
		return runCheckWorker(input, output)
	}
	if os.Getuid() != 0 || os.Geteuid() != 0 {
		return errors.New("nd-java-monitor requires ndsudo root execution")
	}
	switch args[0] {
	case attachOperation:
		return answer(input, output, attach)
	case checkOperation:
		return answer(input, output, func(ctx context.Context, req protocol.Request) protocol.Result {
			return check(ctx, procfs.Root, req)
		})
	default:
		return errors.New("unsupported operation")
	}
}

// answer serves one request.
func answer(input io.Reader, output io.Writer, operation func(context.Context, protocol.Request) protocol.Result) error {
	// The caller's umask must not hide the marker directory from java.plugin.
	unix.Umask(0022)
	reader := bufio.NewReaderSize(input, maxRequest)
	req, err := readRequestWithin(reader, requestDeadline)
	if err != nil {
		return errors.New("invalid request")
	}
	if err := validateRequest(req); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, helperDeadline)
	defer cancel()
	go cancelOnWithdrawal(reader, cancel)
	return json.NewEncoder(output).Encode(operation(ctx, req))
}
