// SPDX-License-Identifier: GPL-3.0-or-later

// Package protocol defines the fixed java.plugin privileged-helper interface.
package protocol

import "fmt"

const (
	Version = 1
	Port    = 19997
	// Discovery must account for prior loads even when the journal is lost.
	// Reject older scans without invalidating existing producer credentials.
	DiscoveryVersion = 2
	MaxProcesses     = 2048
)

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

func (p Process) Instance() string { return fmt.Sprintf("%s-%d:%d", p.BootID, p.PID, p.StartTime) }

type Discovery struct {
	Version   int       `json:"version"`
	Processes []Process `json:"processes"`
}

type AttachRequest struct {
	Version     int    `json:"version"`
	UID         uint32 `json:"uid"`
	GID         uint32 `json:"gid"`
	Application string `json:"application"`
	Certificate string `json:"certificate"`
	PID         int    `json:"pid"`
	StartTime   uint64 `json:"start_time"`
	BootID      string `json:"boot_id"`
	Token       string `json:"token"`
	Port        uint16 `json:"port"`
}

func (r AttachRequest) Instance() string {
	return Process{BootID: r.BootID, PID: r.PID, StartTime: r.StartTime}.Instance()
}

type AttachResult struct {
	Status string `json:"status"`
	Detail string `json:"detail"`
}

const (
	Attached = "Attached"
	Blocked  = "Blocked"
	Unknown  = "Unknown"
)
