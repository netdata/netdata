// SPDX-License-Identifier: GPL-3.0-or-later

package adaptecraid

import (
	"bytes"
	"errors"
	"strings"
)

type logicalDevice struct {
	name      string
	raidLevel string
	status    string
}

func (c *Collector) collectLogicalDevices() (map[string]*logicalDevice, error) {
	bs, err := c.exec.logicalDevicesInfo()
	if err != nil {
		return nil, err
	}
	return parseLogicDevInfo(bs)
}

func isOkLDStatus(ld *logicalDevice) bool {
	// https://github.com/thomas-krenn/check_adaptec_raid/blob/a104fd88deede87df4f07403b44394bffb30c5c3/check_adaptec_raid#L340
	return ld.status == "Optimal"
}

func parseLogicDevInfo(bs []byte) (map[string]*logicalDevice, error) {
	devices := make(map[string]*logicalDevice)

	var ld *logicalDevice

	for line := range bytes.Lines(bs) {
		line = bytes.TrimSpace(line)

		if bytes.HasPrefix(line, []byte("Logical device number")) ||
			bytes.HasPrefix(line, []byte("Logical Device number")) {
			parts := strings.Fields(string(line))
			num := parts[len(parts)-1]
			ld = &logicalDevice{}
			devices[num] = ld
			continue
		}

		if ld == nil {
			continue
		}

		switch {
		case bytes.HasPrefix(line, []byte("Logical device name")),
			bytes.HasPrefix(line, []byte("Logical Device name")):
			ld.name = getColonSepValue(line)
		case bytes.HasPrefix(line, []byte("RAID level")):
			ld.raidLevel = getColonSepValue(line)
		case bytes.HasPrefix(line, []byte("Status of logical device")),
			bytes.HasPrefix(line, []byte("Status of Logical Device")):
			ld.status = getColonSepValue(line)
		}
	}

	if len(devices) == 0 {
		return nil, errors.New("no logical devices found")
	}
	return devices, nil
}
