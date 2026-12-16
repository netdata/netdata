// SPDX-License-Identifier: GPL-3.0-or-later

package megacli

import (
	"bytes"
	"strconv"
)

type megaBBU struct {
	adapterNumber string
	batteryType   string
	temperature   string
	rsoc          string
	asoc          string // apparently can be 0 while relative > 0 (e.g. relative 91%, absolute 0%)
	cycleCount    string
	fullChargeCap string
	designCap     string
}

func (c *Collector) collectBBU() (map[string]*megaBBU, error) {
	bs, err := c.exec.bbuInfo()
	if err != nil {
		return nil, err
	}
	return parseBBUInfo(bs), nil
}

func parseBBUInfo(bs []byte) map[string]*megaBBU {
	bbus := make(map[string]*megaBBU)

	var section string
	var bbu *megaBBU

	for raw := range bytes.Lines(bs) {
		line := bytes.TrimSpace(raw)

		switch {
		case bytes.HasPrefix(line, []byte("BBU status for Adapter")):
			section = "status"
			ad := getColonSepValue(line)
			bbu = bbus[ad]
			if bbu == nil {
				bbu = &megaBBU{adapterNumber: ad}
				bbus[ad] = bbu
			}
			continue
		case bytes.HasPrefix(line, []byte("BBU Capacity Info for Adapter")):
			section = "capacity"
			continue
		case bytes.HasPrefix(line, []byte("BBU Design Info for Adapter")):
			section = "design"
			continue
		case bytes.HasPrefix(line, []byte("BBU Firmware Status")),
			bytes.HasPrefix(line, []byte("BBU GasGauge Status")),
			bytes.HasPrefix(line, []byte("BBU Properties for Adapter")):
			section = ""
			continue
		}

		if bbu == nil {
			continue
		}

		switch section {
		case "status":
			switch {
			case bytes.HasPrefix(line, []byte("BatteryType:")):
				bbu.batteryType = getColonSepValue(line)
			case bytes.HasPrefix(line, []byte("Temperature:")):
				bbu.temperature = getColonSepNumValue(line)
			}
		case "capacity":
			switch {
			case bytes.HasPrefix(line, []byte("Relative State of Charge:")):
				bbu.rsoc = getColonSepNumValue(line)
			case bytes.HasPrefix(line, []byte("Absolute State of charge:")):
				bbu.asoc = getColonSepNumValue(line)
			case bytes.HasPrefix(line, []byte("Full Charge Capacity:")):
				bbu.fullChargeCap = getColonSepNumValue(line)
			case bytes.HasPrefix(line, []byte("Cycle Count:")):
				bbu.cycleCount = getColonSepNumValue(line)
			}
		case "design":
			if bytes.HasPrefix(line, []byte("Design Capacity:")) {
				bbu.designCap = getColonSepNumValue(line)
			}
		}
	}

	return bbus
}

func calcCapDegradationPerc(bbu *megaBBU) (int64, bool) {
	full, err := strconv.ParseInt(bbu.fullChargeCap, 10, 64)
	if err != nil || full == 0 {
		return 0, false
	}
	design, err := strconv.ParseInt(bbu.designCap, 10, 64)
	if err != nil || design == 0 {
		return 0, false
	}

	v := 100 - float64(full)/float64(design)*100

	return int64(v), true
}
