// SPDX-License-Identifier: GPL-3.0-or-later

// Package disks holds the device state that the smartctl collector publishes
// for its Functions after each scan or poll. A published Snapshot and
// everything it references are never modified.
package disks

import "time"

// State says what the last poll learned about a device.
type State string

const (
	// StateOK is a device the last poll read.
	StateOK State = "OK"
	// StateLowPower is a device the last poll skipped so it would not spin up.
	StateLowPower State = "Low power"
	// StateFailed is a device the last poll could not read.
	StateFailed State = "Failed"
)

// Snapshot lists the monitored devices in scan key order.
type Snapshot struct {
	Disks []Disk
}

// Disk is a monitored device and the outcome of its last poll.
type Disk struct {
	Key       string // scan key "name|type", stable within the job
	Name      string // device name smartctl is given
	Type      string // device type smartctl is given
	State     State
	Message   string    // why the last poll skipped or failed the device
	CheckedAt time.Time // when the last poll ran; zero before the first poll
	Reading   *Reading  // the last successful read; nil if no poll read the device
}

// Reading is what one successful smartctl run reported. A nil pointer or an
// empty string is a value the device did not report.
type Reading struct {
	ReadAt          time.Time
	Protocol        string // ATA, SCSI or NVMe
	Model           string
	Serial          string
	Firmware        string
	WWN             string
	Capacity        *int64 // bytes
	RotationRate    *int64 // rpm; 0 is a solid-state device
	LinkSpeed       string // negotiated SATA link speed
	MaxLinkSpeed    string // fastest SATA link speed the device supports
	SmartPassed     *bool
	Temperature     *int64 // Celsius
	PowerOnTime     *int64 // seconds
	PowerCycles     *int64
	EnduranceUsed   *int64 // percent of the rated endurance
	ErrorLogEntries *int64 // ATA summary error log count or NVMe error log entries
	SelfTest        string // ATA status of the last or current self-test
	SelfTestPassed  *bool
	CriticalWarning *int64 // NVMe critical warning bits
	AvailableSpare  *int64 // NVMe, percent
	MediaErrors     *int64 // NVMe
	GrownDefects    *int64 // SCSI grown defect list length
	Attributes      []Attribute
}

// Attribute is one row of the ATA SMART attribute table, in reported order.
type Attribute struct {
	ID            int64
	Name          string
	Value         *int64 // normalized value
	Worst         *int64
	Threshold     *int64
	Raw           string // raw value as smartctl prints it
	RawValue      *int64 // leading number of Raw, the value the decoded charts use
	Prefailure    bool
	UpdatedOnline bool
	WhenFailed    string // "now", "past" or empty
}
