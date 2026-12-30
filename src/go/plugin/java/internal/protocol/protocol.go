// SPDX-License-Identifier: GPL-3.0-or-later

// Package protocol defines what java.plugin, its privileged helper and the
// instrumented JVMs must agree on.
package protocol

import (
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
)

// Version covers requests to the helper and the installed bundle.
const Version = 2

// Commands that ndsudo maps to the helper.
const (
	// AttachCommand loads the agent into a running JVM.
	AttachCommand = "java-attach-v2"
	// CheckCommand examines a JVM without contacting it. It answers whether the
	// application would start with the launch option of Netdata and get the agent, or
	// whether a load into the running JVM would work.
	CheckCommand = "java-check-v2"
)

// Instrumented JVMs keep exporting to this receiver across plugin restarts. The
// agent settings, src/collectors/java.plugin/opentelemetry-javaagent.properties.in,
// contain the same address.
//
// Only a privileged process can open a port below 1024, so no ordinary account
// can receive the exports while java.plugin is not running. glibc's bindresvport
// takes any free port from 512 to 1023. This one is not assigned by IANA.
const (
	ReceiverHost = "127.0.0.1"
	ReceiverPort = 338
	MetricsPath  = "/v1/metrics"
)

// ProcessHeader carries the exporting process as a procfs.ID. The Netdata
// extension, ProcessIdentity.java, sets it.
const ProcessHeader = "x-netdata-java-process"

// Request names one JVM for the helper.
type Request struct {
	Version   int    `json:"version"`
	PID       int    `json:"pid"`
	StartTime uint64 `json:"start_time"`
	UID       uint32 `json:"uid"`
	GID       uint32 `json:"gid"`
	// JAR is the file name of the application.
	JAR string `json:"application"`
	// Running asks CheckCommand about a load into the running JVM, instead of a start
	// with the launch option.
	Running bool `json:"running,omitempty"`
}

func (r Request) ID() procfs.ID {
	return procfs.ID{
		PID:       r.PID,
		StartTime: r.StartTime,
	}
}

// Result is the answer of the helper.
type Result struct {
	Status string `json:"status"`
	Detail string `json:"detail"`
}

// Outcomes of both commands. After an attachment, only Blocked rules out that the
// agent was loaded.
const (
	Blocked = "Blocked"
	Unknown = "Unknown"
	// Attached is the success of AttachCommand.
	Attached = "Attached"
	// Ready is the success of CheckCommand.
	Ready = "Ready"
)

// ValidOutcome reports whether the command can end like this.
func ValidOutcome(command, status string) bool {
	switch status {
	case Blocked, Unknown:
		return true
	case Attached:
		return command == AttachCommand
	case Ready:
		return command == CheckCommand
	default:
		return false
	}
}
