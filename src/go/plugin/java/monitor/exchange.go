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
// It ends with an acknowledgement or the reason for refusing the application.
const (
	contactStage = "CONTACT"
	loadStage    = "LOAD"

	loadAcknowledged = "ACK"

	unsupportedStack     = "STACK"
	conflictingTelemetry = "CONFIG"
	unsupportedJVM       = "JDK"
)

const maxWorkerOutput = 256

// exchange requires separate grants for contacting the JVM and for loading the
// agent. Its result never contains worker output, which the target can control.
func exchange(input io.Writer, output io.Reader, grant func(stage string) error) protocol.AttachResult {
	words := bufio.NewScanner(io.LimitReader(output, maxWorkerOutput))
	for _, stage := range []string{contactStage, loadStage} {
		if !words.Scan() {
			return result(protocol.Blocked, "Worker stopped before loading")
		}
		if words.Text() != stage {
			return result(protocol.Blocked, refusalDetail(words.Text()))
		}
		if err := grant(stage); err != nil {
			return result(protocol.Blocked, err.Error())
		}
		if _, err := fmt.Fprintln(input, stage); err != nil {
			if stage == contactStage {
				return result(protocol.Blocked, "Worker stopped before loading")
			}
			return result(protocol.Unknown, "Load handoff interrupted, no automatic retry")
		}
	}
	if words.Scan() && words.Text() == loadAcknowledged {
		return result(protocol.Attached, "Agent load acknowledged")
	}
	return result(protocol.Unknown, "Agent load outcome unknown, no automatic retry")
}

func refusalDetail(word string) string {
	switch word {
	case unsupportedStack:
		return "Unsupported Spring Boot, Tomcat or HikariCP application"
	case conflictingTelemetry:
		return "Existing instrumentation or conflicting telemetry configuration"
	case unsupportedJVM:
		return "Unsupported JVM version or vendor"
	default:
		return "JVM or instrumentation unavailable"
	}
}

func result(status, detail string) protocol.AttachResult {
	return protocol.AttachResult{Status: status, Detail: detail}
}
