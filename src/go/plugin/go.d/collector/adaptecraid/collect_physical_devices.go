// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package adaptecraid

import (
	"bytes"
	"errors"
	"math"
	"strconv"
	"strings"
)

type physicalDevice struct {
	state    string
	location string
	vendor   string
	model    string

	// NaN when the report has no number for the reading.
	smartWarnings float64
	temperature   float64 // Celsius
}

func (d *physicalDevice) healthy() bool {
	// https://github.com/thomas-krenn/check_adaptec_raid/blob/a104fd88deede87df4f07403b44394bffb30c5c3/check_adaptec_raid#L455
	switch d.state {
	case "Online",
		"Global Hot-Spare",
		"Dedicated Hot-Spare",
		"Pooled Hot-Spare",
		"Hot Spare",
		"Ready",
		"Online (JBOD)",
		"Raw (Pass Through)":
		return true
	}
	return false
}

func (c *Collector) readPhysicalDevices() (map[string]*physicalDevice, error) {
	report, err := c.arcconf.physicalDevices()
	if err != nil {
		return nil, err
	}
	return parsePhysicalDevices(report)
}

// parsePhysicalDevices returns the drives of a GETCONFIG PD report by device number.
func parsePhysicalDevices(report []byte) (map[string]*physicalDevice, error) {
	devices := make(map[string]*physicalDevice)

	var number string
	var device *physicalDevice

	for line := range bytes.Lines(report) {
		line = bytes.TrimSpace(line)

		if after, ok := bytes.CutPrefix(line, []byte("Device #")); ok {
			number = string(after)
			device = &physicalDevice{
				smartWarnings: math.NaN(),
				temperature:   math.NaN(),
			}
			devices[number] = device
			continue
		}

		if device == nil {
			continue
		}

		switch {
		case bytes.HasPrefix(line, []byte("Device is")):
			// Skip other devices, such as "Device is an Enclosure Services Device".
			if string(line) != "Device is a Hard drive" {
				delete(devices, number)
				device = nil
			}
		case bytes.HasPrefix(line, []byte("State")):
			device.state = fieldValue(line)
		case bytes.HasPrefix(line, []byte("Reported Location")):
			device.location = fieldValue(line)
		case bytes.HasPrefix(line, []byte("Vendor")):
			device.vendor = fieldValue(line)
		case bytes.HasPrefix(line, []byte("Model")):
			device.model = fieldValue(line)
		case bytes.HasPrefix(line, []byte("S.M.A.R.T. warnings")):
			device.smartWarnings = parseReading(fieldValue(line))
		case bytes.HasPrefix(line, []byte("Temperature")):
			// "42 C/ 107 F", "Not Supported" or blank.
			celsius, _, _ := strings.Cut(fieldValue(line), " ")
			device.temperature = parseReading(celsius)
		}
	}

	if len(devices) == 0 {
		return nil, errors.New("no physical devices found")
	}

	return devices, nil
}

func parseReading(s string) float64 {
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return math.NaN()
	}
	return float64(v)
}
