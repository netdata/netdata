// SPDX-License-Identifier: GPL-3.0-or-later

package nvmefunc

import "time"

// Snapshot is the result of one collection: the controllers the collector
// monitors, their identity and their health logs. It is immutable once published.
type Snapshot struct {
	CollectedAt time.Time // when the collection that built it ended
	ListedAt    time.Time // when nvme-cli last listed the controllers
	Controllers []Controller
}

// Controller is one NVMe controller: one row of the table.
type Controller struct {
	Device            string // controller device name, such as nvme0
	Model             string
	Serial            string
	Firmware          string
	Transport         string  // listed from nvme-cli 2.11 on
	Address           string  // listed from nvme-cli 2.11 on
	Namespaces        int     // namespaces listed for the controller
	NamespaceCapacity float64 // bytes in those namespaces; NaN when a size is unknown
	HealthLog         HealthLog
	Health            Health // meaningful only when HealthLog is HealthLogRead
}

// HealthLog is the outcome of reading a controller's SMART log in the collection.
type HealthLog string

const (
	HealthLogRead       HealthLog = "read"
	HealthLogUnreadable HealthLog = "unreadable" // nvme smart-log failed
	HealthLogNotRead    HealthLog = "not read"   // nvme list failed, so no log was read
)

// Health is a controller's SMART log in the units the charts use. NaN marks a
// value the log does not report.
type Health struct {
	CriticalWarnings float64 // bit mask
	Temperature      float64 // Celsius
	PercentageUsed   float64
	AvailableSpare   float64
	SpareThreshold   float64
	DataRead         float64 // bytes
	DataWritten      float64 // bytes
	PowerOnTime      float64 // seconds
	PowerCycles      float64
	UnsafeShutdowns  float64
	MediaErrors      float64
	ErrorLogEntries  float64
	WarningTempTime  float64 // seconds
	CriticalTempTime float64 // seconds
}
