// SPDX-License-Identifier: GPL-3.0-or-later

package nvidia_smi

import (
	_ "embed"
	"math"
	"strconv"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

//go:embed charts.yaml
var chartTemplateYAML string

func (c *Collector) ChartTemplateYAML() string {
	return chartTemplateYAML
}

// The first inventory containing a GPU fixes its labels and optional charts until it disappears.
// Keep only capabilities and labels here. Every measurement comes from the current sample.
type gpuCharts struct {
	labels            metrix.LabelSet
	fan               bool
	utilization       bool
	memoryUtilization bool
	decoder           bool
	encoder           bool
	voltage           bool
	power             bool
	mig               bool
}

type migKey struct {
	uuid       string
	instanceID string
}

func (c *Collector) migLabels(key migKey, productName string) metrix.LabelSet {
	if labels, ok := c.migs[key]; ok {
		return labels
	}
	return c.metrics.meter.LabelSet(
		metrix.Label{
			Key:   "gpu_uuid",
			Value: key.uuid,
		},
		metrix.Label{
			Key:   "gpu_product_name",
			Value: productName,
		},
		metrix.Label{
			Key:   "gpu_instance_id",
			Value: key.instanceID,
		},
	)
}

func (c *Collector) newGPUCharts(gpu *gpuInfo, index int) *gpuCharts {
	return &gpuCharts{
		labels: c.metrics.meter.LabelSet(
			metrix.Label{
				Key:   "uuid",
				Value: gpu.UUID,
			},
			metrix.Label{
				Key:   "index",
				Value: strconv.Itoa(index),
			},
			metrix.Label{
				Key:   "product_name",
				Value: gpu.ProductName,
			},
		),
		fan:               isValidValue(gpu.FanSpeed),
		utilization:       isValidValue(gpu.GPUUtil),
		memoryUtilization: isValidValue(gpu.MemoryUtil),
		decoder:           isValidValue(gpu.DecoderUtil),
		encoder:           isValidValue(gpu.EncoderUtil),
		voltage:           isValidValue(gpu.Voltage),
		power:             !math.IsNaN(parseReading(gpu.powerDraw())),
		mig:               isValidValue(gpu.MIGMode),
	}
}
