// SPDX-License-Identifier: GPL-3.0-or-later

package adaptecraid

import (
	"bytes"
	"errors"
	"math"
	"strconv"
	"strings"
)

type physicalDevice struct {
	number        string
	state         string
	location      string
	vendor        string
	model         string
	smartWarnings float64
	temperature   float64
}

func (c *Collector) collectPhysicalDevices() (map[string]*physicalDevice, error) {
	bs, err := c.exec.physicalDevicesInfo()
	if err != nil {
		return nil, err
	}
	return parsePhysDevInfo(bs)
}

func isOkPDState(pd *physicalDevice) bool {
	// https://github.com/thomas-krenn/check_adaptec_raid/blob/a104fd88deede87df4f07403b44394bffb30c5c3/check_adaptec_raid#L455
	switch pd.state {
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

func parsePhysDevInfo(bs []byte) (map[string]*physicalDevice, error) {
	devices := make(map[string]*physicalDevice)

	var pd *physicalDevice

	for line := range bytes.Lines(bs) {
		line = bytes.TrimSpace(line)

		if after, ok := bytes.CutPrefix(line, []byte("Device #")); ok {
			num := string(after)
			pd = &physicalDevice{
				number:        num,
				smartWarnings: math.NaN(),
				temperature:   math.NaN(),
			}
			devices[num] = pd
			continue
		}

		if pd == nil {
			continue
		}

		switch {
		case bytes.HasPrefix(line, []byte("Device is")):
			// Skip non-disk entries such as "Device is an Enclosure Services Device".
			if string(line) != "Device is a Hard drive" {
				delete(devices, pd.number)
				pd = nil
			}
		case bytes.HasPrefix(line, []byte("State")):
			pd.state = getColonSepValue(line)
		case bytes.HasPrefix(line, []byte("Reported Location")):
			pd.location = getColonSepValue(line)
		case bytes.HasPrefix(line, []byte("Vendor")):
			pd.vendor = getColonSepValue(line)
		case bytes.HasPrefix(line, []byte("Model")):
			pd.model = getColonSepValue(line)
		case bytes.HasPrefix(line, []byte("S.M.A.R.T. warnings")):
			pd.smartWarnings = integerReading(getColonSepValue(line))
		case bytes.HasPrefix(line, []byte("Temperature")):
			// "42 C/ 107 F", "Not Supported" or a blank reading.
			if fields := strings.Fields(getColonSepValue(line)); len(fields) > 0 {
				pd.temperature = integerReading(fields[0])
			}
		}
	}

	if len(devices) == 0 {
		return nil, errors.New("no physical devices found")
	}
	return devices, nil
}

func integerReading(s string) float64 {
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return math.NaN()
	}
	return float64(v)
}
