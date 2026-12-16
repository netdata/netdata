// SPDX-License-Identifier: GPL-3.0-or-later

package nvidia_smi

import "encoding/xml"

type gpusInfo struct {
	XMLName xml.Name  `xml:"nvidia_smi_log"`
	GPUs    []gpuInfo `xml:"gpu"`
}

type gpuInfo struct {
	ProductName      string             `xml:"product_name"`
	UUID             string             `xml:"uuid"`
	FanSpeed         string             `xml:"fan_speed"`
	PerformanceState string             `xml:"performance_state"`
	MIGMode          string             `xml:"mig_mode>current_mig"`
	MIGDevices       []gpuMIGDeviceInfo `xml:"mig_devices>mig_device"`
	TxUtil           string             `xml:"pci>tx_util"`
	RxUtil           string             `xml:"pci>rx_util"`
	MaxLinkGen       string             `xml:"pci>pci_gpu_link_info>pcie_gen>max_link_gen"`
	MaxLinkWidth     string             `xml:"pci>pci_gpu_link_info>link_widths>max_link_width"`
	GPUUtil          string             `xml:"utilization>gpu_util"`
	MemoryUtil       string             `xml:"utilization>memory_util"`
	EncoderUtil      string             `xml:"utilization>encoder_util"`
	DecoderUtil      string             `xml:"utilization>decoder_util"`
	FBMemory         memoryUsage        `xml:"fb_memory_usage"`
	BAR1Memory       memoryUsage        `xml:"bar1_memory_usage"`
	Temperature      string             `xml:"temperature>gpu_temp"`
	GraphicsClock    string             `xml:"clocks>graphics_clock"`
	SMClock          string             `xml:"clocks>sm_clock"`
	MemoryClock      string             `xml:"clocks>mem_clock"`
	VideoClock       string             `xml:"clocks>video_clock"`
	PowerDraw        string             `xml:"power_readings>power_draw"`
	GPUPowerDraw     string             `xml:"gpu_power_readings>power_draw"`
	InstantPowerDraw string             `xml:"gpu_power_readings>instant_power_draw"`
	AveragePowerDraw string             `xml:"gpu_power_readings>average_power_draw"`
	Voltage          string             `xml:"voltage>graphics_volt"`
}

type gpuMIGDeviceInfo struct {
	GPUInstanceID string      `xml:"gpu_instance_id"`
	FBMemory      memoryUsage `xml:"fb_memory_usage"`
	BAR1Memory    memoryUsage `xml:"bar1_memory_usage"`
}

type memoryUsage struct {
	Free     string `xml:"free"`
	Used     string `xml:"used"`
	Reserved string `xml:"reserved"`
}
