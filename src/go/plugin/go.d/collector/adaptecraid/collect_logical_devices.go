// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package adaptecraid

import (
	"bytes"
	"errors"
)

type logicalDevice struct {
	name      string
	raidLevel string
	status    string
}

func (d *logicalDevice) healthy() bool {
	// https://github.com/thomas-krenn/check_adaptec_raid/blob/a104fd88deede87df4f07403b44394bffb30c5c3/check_adaptec_raid#L340
	return d.status == "Optimal"
}

func (c *Collector) readLogicalDevices() (map[string]*logicalDevice, error) {
	report, err := c.arcconf.logicalDevices()
	if err != nil {
		return nil, err
	}
	return parseLogicalDevices(report)
}

// parseLogicalDevices returns the devices of a GETCONFIG LD report by device number. Field names differ in letter case
// between arcconf versions.
func parseLogicalDevices(report []byte) (map[string]*logicalDevice, error) {
	devices := make(map[string]*logicalDevice)

	var device *logicalDevice

	for line := range bytes.Lines(report) {
		line = bytes.TrimSpace(line)

		if bytes.HasPrefix(line, []byte("Logical device number")) ||
			bytes.HasPrefix(line, []byte("Logical Device number")) {
			fields := bytes.Fields(line)
			number := string(fields[len(fields)-1])
			device = &logicalDevice{}
			devices[number] = device
			continue
		}

		if device == nil {
			continue
		}

		switch {
		case bytes.HasPrefix(line, []byte("Logical device name")),
			bytes.HasPrefix(line, []byte("Logical Device name")):
			device.name = fieldValue(line)
		case bytes.HasPrefix(line, []byte("RAID level")):
			device.raidLevel = fieldValue(line)
		case bytes.HasPrefix(line, []byte("Status of logical device")),
			bytes.HasPrefix(line, []byte("Status of Logical Device")):
			device.status = fieldValue(line)
		}
	}

	if len(devices) == 0 {
		return nil, errors.New("no logical devices found")
	}

	return devices, nil
}
