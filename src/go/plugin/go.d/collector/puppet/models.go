// SPDX-License-Identifier: GPL-3.0-or-later

package puppet

// servicesResponse is the part of the status response that the charts need. Puppet Server reports each of its services
// under a key of its own, and the metrics of its JVM under the status service.
type servicesResponse struct {
	StatusService *struct {
		Status struct {
			Experimental struct {
				JVMMetrics *jvmMetrics `json:"jvm-metrics"`
			} `json:"experimental"`
		} `json:"status"`
	} `json:"status-service"`
}

type jvmMetrics struct {
	// Percent of the CPU time of all CPUs, up to 100.
	CPUUsage   float64 `json:"cpu-usage"`
	GCCPUUsage float64 `json:"gc-cpu-usage"`

	HeapMemory      memoryUsage         `json:"heap-memory"`
	NonHeapMemory   memoryUsage         `json:"non-heap-memory"`
	FileDescriptors fileDescriptorUsage `json:"file-descriptors"`
}

// memoryUsage is in bytes. Max is -1 when the JVM has no limit.
type memoryUsage struct {
	Committed int64 `json:"committed"`
	Init      int64 `json:"init"`
	Max       int64 `json:"max"`
	Used      int64 `json:"used"`
}

type fileDescriptorUsage struct {
	Used int64 `json:"used"`
	Max  int64 `json:"max"`
}
