// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package nvidia_smi

import (
	"encoding/xml"
	"math"
	"strconv"
	"strings"
)

// gpuInfo is one <gpu> element. Values are kept as nvidia-smi prints them, with units, because "N/A" and a missing
// element mean that the GPU does not support a reading or cannot provide it now.
type gpuInfo struct {
	ProductName      string          `xml:"product_name"`
	UUID             string          `xml:"uuid"`
	FanSpeed         string          `xml:"fan_speed"`
	PerformanceState string          `xml:"performance_state"`
	MIGMode          string          `xml:"mig_mode>current_mig"`
	MIGDevices       []migDeviceInfo `xml:"mig_devices>mig_device"`
	TxUtil           string          `xml:"pci>tx_util"`
	RxUtil           string          `xml:"pci>rx_util"`
	MaxLinkGen       string          `xml:"pci>pci_gpu_link_info>pcie_gen>max_link_gen"`
	MaxLinkWidth     string          `xml:"pci>pci_gpu_link_info>link_widths>max_link_width"`
	GPUUtil          string          `xml:"utilization>gpu_util"`
	MemoryUtil       string          `xml:"utilization>memory_util"`
	EncoderUtil      string          `xml:"utilization>encoder_util"`
	DecoderUtil      string          `xml:"utilization>decoder_util"`
	FBMemory         memoryUsage     `xml:"fb_memory_usage"`
	BAR1Memory       memoryUsage     `xml:"bar1_memory_usage"`
	Temperature      string          `xml:"temperature>gpu_temp"`
	GraphicsClock    string          `xml:"clocks>graphics_clock"`
	SMClock          string          `xml:"clocks>sm_clock"`
	MemoryClock      string          `xml:"clocks>mem_clock"`
	VideoClock       string          `xml:"clocks>video_clock"`
	PowerDraw        string          `xml:"power_readings>power_draw"`
	GPUPowerDraw     string          `xml:"gpu_power_readings>power_draw"`
	InstantPowerDraw string          `xml:"gpu_power_readings>instant_power_draw"`
	AveragePowerDraw string          `xml:"gpu_power_readings>average_power_draw"`
	Voltage          string          `xml:"voltage>graphics_volt"`
}

type migDeviceInfo struct {
	GPUInstanceID string      `xml:"gpu_instance_id"`
	FBMemory      memoryUsage `xml:"fb_memory_usage"`
	BAR1Memory    memoryUsage `xml:"bar1_memory_usage"`
}

type memoryUsage struct {
	Free     string `xml:"free"`
	Used     string `xml:"used"`
	Reserved string `xml:"reserved"`
}

func parseGPUs(data []byte) ([]gpuInfo, error) {
	var log struct {
		XMLName xml.Name  `xml:"nvidia_smi_log"`
		GPUs    []gpuInfo `xml:"gpu"`
	}
	if err := xml.Unmarshal(data, &log); err != nil {
		return nil, err
	}
	return log.GPUs, nil
}

// powerDraw returns the first power draw that is a number. Its location in the XML depends on the driver version.
func (g *gpuInfo) powerDraw() string {
	for _, value := range []string{g.PowerDraw, g.GPUPowerDraw, g.InstantPowerDraw, g.AveragePowerDraw} {
		if !math.IsNaN(parseReading(value)) {
			return value
		}
	}
	return ""
}

// maxPCIeRate returns the maximum transfer rate of the PCIe link in bytes per second, NaN when it is unknown.
func (g *gpuInfo) maxPCIeRate() float64 {
	var speed, encoding float64 // GT/s per lane and the share of it lost to line encoding
	switch g.MaxLinkGen {
	case "1":
		speed, encoding = 2.5, 1.0/5.0
	case "2":
		speed, encoding = 5, 1.0/5.0
	case "3":
		speed, encoding = 8, 2.0/130.0
	case "4":
		speed, encoding = 16, 2.0/130.0
	case "5":
		speed, encoding = 32, 2.0/130.0
	default:
		return math.NaN()
	}
	width := parseReading(strings.TrimSuffix(g.MaxLinkWidth, "x"))

	// Maximum PCIe Bandwidth = SPEED * WIDTH * (1 - ENCODING) - 1Gb/s
	// https://enterprise-support.nvidia.com/s/article/understanding-pcie-configuration-for-maximum-performance
	gbps := speed*width*(1-encoding) - 1
	if math.IsNaN(gbps) || gbps <= 0 {
		return math.NaN()
	}
	return gbps * 1e9 / 8
}

// isValidValue reports whether nvidia-smi provided a value. The value can still be a message instead of a number.
func isValidValue(v string) bool {
	v = strings.TrimSpace(v)
	return v != "" && v != "N/A" && v != "[N/A]"
}

// parseReading returns the number in a value such as "45 C", NaN when there is none.
func parseReading(s string) float64 {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return math.NaN()
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || math.IsInf(v, 0) {
		return math.NaN()
	}
	return v
}
