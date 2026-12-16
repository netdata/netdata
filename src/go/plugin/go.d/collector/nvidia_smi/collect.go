// SPDX-License-Identifier: GPL-3.0-or-later

package nvidia_smi

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// Check discovers the same chart capabilities as a poll, outside a metric-store cycle.
func (c *Collector) poll(ctx context.Context, checkOnly bool) error {
	if c.exec == nil {
		return errors.New("nvidia-smi exec is not initialized")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if checkOnly {
		if err := c.exec.start(ctx); err != nil {
			return err
		}
	}
	data, err := c.exec.queryGPUInfo(ctx)
	if err != nil {
		return fmt.Errorf("query nvidia-smi GPU info: %w", err)
	}

	var info gpusInfo
	if err := xml.Unmarshal(data, &info); err != nil {
		return fmt.Errorf("decode nvidia-smi XML: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	gpus := make(map[string]*gpuCharts, len(info.GPUs))
	migs := make(map[migKey]metrix.LabelSet)
	for i := range info.GPUs {
		gpu := &info.GPUs[i]
		if !isValidValue(gpu.UUID) {
			continue
		}
		charts := c.gpus[gpu.UUID]
		if charts == nil {
			charts = c.newGPUCharts(gpu, i)
		}
		gpus[gpu.UUID] = charts
		for _, device := range gpu.MIGDevices {
			if isValidValue(device.GPUInstanceID) {
				key := migKey{
					uuid:       gpu.UUID,
					instanceID: device.GPUInstanceID,
				}
				migs[key] = c.migLabels(key, gpu.ProductName)
			}
		}
		if !checkOnly {
			c.metrics.writeGPU(gpu, charts)
			c.metrics.writeMIGDevices(gpu, migs)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// An empty inventory fails detection but lets a running job retire the last GPU.
	if checkOnly && len(gpus) == 0 {
		return errors.New("no metrics collected")
	}
	c.gpus, c.migs = gpus, migs
	return nil
}

// The power field moved between driver versions. Prefer the legacy reading when both exist.
func (gpu *gpuInfo) powerDraw() string {
	for _, value := range []string{gpu.PowerDraw, gpu.GPUPowerDraw, gpu.InstantPowerDraw, gpu.AveragePowerDraw} {
		if isValidValue(value) {
			return value
		}
	}
	return ""
}

func calcMaxPCIEBandwidth(gpu *gpuInfo) float64 {
	gen := gpu.MaxLinkGen
	width := strings.TrimSuffix(gpu.MaxLinkWidth, "x")

	if !isValidValue(gen) || !isValidValue(width) {
		return 0
	}

	// https://enterprise-support.nvidia.com/s/article/understanding-pcie-configuration-for-maximum-performance
	var speed, enc float64
	switch gen {
	case "1":
		speed, enc = 2.5, 1.0/5.0
	case "2":
		speed, enc = 5, 1.0/5.0
	case "3":
		speed, enc = 8, 2.0/130.0
	case "4":
		speed, enc = 16, 2.0/130.0
	case "5":
		speed, enc = 32, 2.0/130.0
	default:
		return 0
	}

	// Maximum PCIe Bandwidth = SPEED * WIDTH * (1 - ENCODING) - 1Gb/s
	return (speed*parseReading(width)*(1-enc) - 1) * 1e9 / 8 // Gb/s => bytes
}

func isValidValue(v string) bool {
	v = strings.TrimSpace(v)
	return v != "" && v != "N/A" && v != "[N/A]"
}

// Snapshot MeasureSets use NaN to keep a dimension with a gap.
func parseReading(s string) float64 {
	if !isValidValue(s) {
		return math.NaN()
	}
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, " \t\r\n"); i != -1 {
		s = s[:i]
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsInf(v, 0) {
		return math.NaN()
	}
	return v
}
