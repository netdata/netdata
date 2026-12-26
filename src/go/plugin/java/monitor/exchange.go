// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"bufio"
	"fmt"
	"io"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// Require separate grants for contacting the JVM and for loading the agent.
// A worker may only return a fixed status, never arbitrary target-controlled text.
func exchange(input io.Writer, output io.Reader, grant func(bool) error) protocol.AttachResult {
	scanner := bufio.NewScanner(io.LimitReader(output, 256))
	for _, stage := range []string{"CONTACT", "LOAD"} {
		if !scanner.Scan() {
			return result(protocol.Blocked, "Worker stopped before loading")
		}
		if scanner.Text() != stage {
			switch scanner.Text() {
			case "STACK":
				return result(protocol.Blocked, "Unsupported Spring Boot, Tomcat or HikariCP application")
			case "CONFIG":
				return result(protocol.Blocked, "Existing instrumentation or conflicting telemetry configuration")
			case "JDK":
				return result(protocol.Blocked, "Unsupported JVM version or vendor")
			default:
				return result(protocol.Blocked, "JVM or instrumentation unavailable")
			}
		}
		if err := grant(stage == "LOAD"); err != nil {
			return result(protocol.Blocked, err.Error())
		}
		if _, err := fmt.Fprintln(input, stage); err != nil {
			if stage == "CONTACT" {
				return result(protocol.Blocked, "Worker stopped before loading")
			}
			return result(protocol.Unknown, "Load handoff interrupted, no automatic retry")
		}
	}
	if scanner.Scan() && scanner.Text() == "ACK" {
		return result(protocol.Attached, "Agent load acknowledged")
	}
	return result(protocol.Unknown, "Agent load outcome unknown, no automatic retry")
}

func result(status, detail string) protocol.AttachResult {
	return protocol.AttachResult{Status: status, Detail: detail}
}
