// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"bufio"
	"fmt"
	"io"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// Words shared with the Attach client, src/collectors/java.plugin/NetdataAttach.java.
// It announces each stage and continues only when the supervisor repeats the word.
// It ends with an acknowledgement or a reason that protocol.RefusalDetail explains.
const (
	contactStage = "CONTACT"
	loadStage    = "LOAD"

	loadAcknowledged = "ACK"
)

const maxWorkerOutput = 256

// Next steps after an attempt without a clear reason.
const (
	tryAgain = ". Restart the job to try again."
	noRetry  = ", no automatic retry. If no data comes, restart the application."
)

// exchange requires separate grants for contacting the JVM and for loading the
// agent. Its result never contains worker output, which the target can control.
func exchange(input io.Writer, output io.Reader, grant func(stage string) error) protocol.Result {
	words := bufio.NewScanner(io.LimitReader(output, maxWorkerOutput))
	for _, stage := range []string{contactStage, loadStage} {
		if !words.Scan() {
			return result(protocol.Blocked, "Worker stopped before loading"+tryAgain)
		}
		if words.Text() != stage {
			return result(protocol.Blocked, protocol.RefusalDetail(words.Text()))
		}
		if err := grant(stage); err != nil {
			return result(protocol.Blocked, err.Error())
		}
		if _, err := fmt.Fprintln(input, stage); err != nil {
			if stage == contactStage {
				return result(protocol.Blocked, "Worker stopped before loading"+tryAgain)
			}
			return result(protocol.Unknown, "Load handoff interrupted"+noRetry)
		}
	}
	if words.Scan() && words.Text() == loadAcknowledged {
		return result(protocol.Attached, "Agent load acknowledged")
	}
	return result(protocol.Unknown, "Agent load outcome unknown"+noRetry)
}

// Answers of the client to a check. Any other one is a reason for a refusal.
const readyForLaunchOption = "READY"

// readCheck returns what the client has found, in words of the helper only.
func readCheck(output io.Reader) protocol.Result {
	words := bufio.NewScanner(io.LimitReader(output, maxWorkerOutput))
	words.Scan()
	if words.Text() == readyForLaunchOption {
		return result(protocol.Ready, "")
	}
	return result(protocol.Blocked, protocol.RefusalDetail(words.Text()))
}

func result(status, detail string) protocol.Result {
	return protocol.Result{Status: status, Detail: detail}
}
