// SPDX-License-Identifier: GPL-3.0-or-later

// Package protocol defines what java.plugin, its privileged helper and the
// instrumented JVMs must agree on.
package protocol

import (
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
)

// Version covers attach requests and the installed bundle.
const Version = 2

// AttachCommand is what ndsudo maps to the helper.
const AttachCommand = "java-attach-v2"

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

type AttachRequest struct {
	Version   int    `json:"version"`
	PID       int    `json:"pid"`
	StartTime uint64 `json:"start_time"`
	UID       uint32 `json:"uid"`
	GID       uint32 `json:"gid"`
	// JAR is the file name of the application.
	JAR string `json:"application"`
}

func (r AttachRequest) ID() procfs.ID {
	return procfs.ID{
		PID:       r.PID,
		StartTime: r.StartTime,
	}
}

type AttachResult struct {
	Status string `json:"status"`
	Detail string `json:"detail"`
}

// Attachment outcomes. Only Blocked rules out that the agent was loaded.
const (
	Attached = "Attached"
	Blocked  = "Blocked"
	Unknown  = "Unknown"
)

func ValidOutcome(status string) bool {
	return status == Attached || status == Blocked || status == Unknown
}
