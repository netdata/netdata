// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package nvidia_smi

import (
	"strconv"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// trackedGPU holds what stays fixed from the first listing of a GPU until it leaves the listing: its labels and the
// optional charts it has. A reading that becomes unavailable later is a gap in its chart.
type trackedGPU struct {
	uuid        string
	productName string
	labels      metrix.LabelSet

	readings   []optionalReading
	hasMIGMode bool
}

// trackGPUs replaces the tracked GPUs with the listed ones. A GPU without a UUID is skipped.
func (c *Collector) trackGPUs(listed []gpuInfo) {
	gpus := make(map[string]*trackedGPU, len(listed))
	for i := range listed {
		info := &listed[i]
		if !isValidValue(info.UUID) {
			continue
		}
		gpu, ok := c.gpus[info.UUID]
		if !ok {
			gpu = c.newTrackedGPU(info, i)
		}
		gpus[info.UUID] = gpu
	}
	c.gpus = gpus
}

func (c *Collector) newTrackedGPU(info *gpuInfo, index int) *trackedGPU {
	gpu := &trackedGPU{
		uuid:        info.UUID,
		productName: info.ProductName,
		labels: c.mx.meter.LabelSet(
			metrix.Label{
				Key:   "uuid",
				Value: info.UUID,
			},
			metrix.Label{
				Key:   "index",
				Value: strconv.Itoa(index),
			},
			metrix.Label{
				Key:   "product_name",
				Value: info.ProductName,
			},
		),
		hasMIGMode: isValidValue(info.MIGMode),
	}
	for _, reading := range c.mx.optional {
		if isValidValue(reading.value(info)) {
			gpu.readings = append(gpu.readings, reading)
		}
	}
	return gpu
}
