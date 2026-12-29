// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"context"
	"io"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// check tells whether the application would start with the launch option and get the
// agent. It changes nothing and does not contact the JVM.
func check(ctx context.Context, req protocol.Request) protocol.Result {
	if err := checkLaunchable(procfs.Root, req); err != nil {
		return result(protocol.Blocked, err.Error())
	}
	if err := checkBundle(); err != nil {
		return result(protocol.Blocked, err.Error())
	}
	return askWorker(ctx, func(exchange func(io.Writer, io.Reader)) error {
		return superviseWorker(ctx, checkWorkerOperation, req, exchange)
	})
}

// askWorker returns the answer of the worker if the worker also ends well.
func askWorker(ctx context.Context, run func(exchange func(io.Writer, io.Reader)) error) protocol.Result {
	outcome := result(protocol.Blocked, protocol.RefusalDetail(""))
	err := run(func(_ io.Writer, output io.Reader) { outcome = readCheck(output) })
	// Whatever the worker has said, the launch option must not be offered in doubt.
	switch {
	case ctx.Err() != nil:
		return result(protocol.Unknown, "The check of the application did not finish. Restart the job to repeat it.")
	case err != nil:
		return result(protocol.Blocked, protocol.RefusalDetail(""))
	default:
		return outcome
	}
}
