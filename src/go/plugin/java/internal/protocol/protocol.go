// SPDX-License-Identifier: GPL-3.0-or-later

// Package protocol defines what java.plugin, its privileged helper and the
// instrumented JVMs must agree on.
package protocol

import (
	"encoding/hex"
	"fmt"
)

const (
	// Version covers attach requests, saved attempts and the installed bundle.
	Version = 1
	// DiscoveryVersion covers scans only. They must report prior loads even when
	// the journal is lost, so older scans are rejected without invalidating the
	// credentials of running producers.
	DiscoveryVersion = 2

	// MaxProcesses bounds one scan so that it fits MaxResponseSize.
	MaxProcesses    = 2048
	MaxResponseSize = 1 << 20
)

// Commands that ndsudo maps to the helper.
const (
	DiscoverCommand = "java-discover-v1"
	AttachCommand   = "java-attach-v1"
)

// Instrumented JVMs keep exporting to this receiver across plugin restarts.
const (
	ReceiverHost = "127.0.0.1"
	ReceiverPort = 19997
	MetricsPath  = "/v1/metrics"
	TokenHeader  = "x-netdata-java-token"
	// TokenSize is the number of random bytes in a token, sent as hexadecimal.
	TokenSize = 32
)

// UnnamedApplication labels a JVM whose application JAR is not known.
const UnnamedApplication = "java"

func ValidToken(token string) bool {
	data, err := hex.DecodeString(token)
	return err == nil && len(data) == TokenSize
}

type Process struct {
	PID         int    `json:"pid"`
	StartTime   uint64 `json:"start_time"`
	BootID      string `json:"boot_id"`
	UID         uint32 `json:"uid"`
	GID         uint32 `json:"gid"`
	Application string `json:"application"`
	Location    string `json:"location"`
	Eligible    bool   `json:"eligible"`
	Reason      string `json:"reason,omitempty"`
	// PriorLoad with no application means only the boot-local marker was visible.
	PriorLoad bool `json:"prior_load,omitempty"`
}

// Instance identifies one JVM process. A PID alone can be reused.
func (p Process) Instance() string {
	return fmt.Sprintf("%s-%d:%d", p.BootID, p.PID, p.StartTime)
}

type Discovery struct {
	Version   int       `json:"version"`
	Processes []Process `json:"processes"`
}

type AttachRequest struct {
	Version     int    `json:"version"`
	PID         int    `json:"pid"`
	StartTime   uint64 `json:"start_time"`
	BootID      string `json:"boot_id"`
	UID         uint32 `json:"uid"`
	GID         uint32 `json:"gid"`
	Application string `json:"application"`
	Token       string `json:"token"`
	Port        uint16 `json:"port"`
	Certificate string `json:"certificate"`
}

func (r AttachRequest) Instance() string {
	return Process{BootID: r.BootID, PID: r.PID, StartTime: r.StartTime}.Instance()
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
