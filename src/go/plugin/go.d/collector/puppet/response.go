// SPDX-License-Identifier: GPL-3.0-or-later

package puppet

type statusServiceResponse struct {
	StatusService *struct {
		Status struct {
			Experimental struct {
				JVMMetrics *jvmMetrics `json:"jvm-metrics"`
			} `json:"experimental"`
		} `json:"status"`
	} `json:"status-service"`
}

type jvmMetrics struct {
	CPUUsage        float64     `json:"cpu-usage"`
	GCCPUUsage      float64     `json:"gc-cpu-usage"`
	HeapMemory      memoryUsage `json:"heap-memory"`
	NonHeapMemory   memoryUsage `json:"non-heap-memory"`
	FileDescriptors struct {
		Used int `json:"used"`
		Max  int `json:"max"`
	} `json:"file-descriptors"`
}

type memoryUsage struct {
	Committed int64 `json:"committed"`
	Init      int64 `json:"init"`
	Max       int64 `json:"max"`
	Used      int64 `json:"used"`
}
