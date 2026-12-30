// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"io"
	"os"
	"time"
)

const agentWriteTimeout = 5 * time.Second

// agentOutput ends the plugin when the Agent stops reading its output.
// A wedged parent cannot be allowed to leave an injector running indefinitely.
// Exit releases the helper control pipe. The load markers remain for the next owner.
type agentOutput struct{ dst io.Writer }

func (o agentOutput) Write(p []byte) (int, error) {
	deadline := time.AfterFunc(agentWriteTimeout, func() { os.Exit(1) })
	defer deadline.Stop()
	return o.dst.Write(p)
}
