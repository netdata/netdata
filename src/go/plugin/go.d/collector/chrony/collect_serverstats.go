// SPDX-License-Identifier: GPL-3.0-or-later

package chrony

import (
	"bytes"
	"errors"
	"math"
	"strconv"
)

type packetTotals struct {
	ntpReceived, ntpDropped         float64
	commandReceived, commandDropped float64
}

func missingPacketTotals() packetTotals {
	return packetTotals{
		ntpReceived:     math.NaN(),
		ntpDropped:      math.NaN(),
		commandReceived: math.NaN(),
		commandDropped:  math.NaN(),
	}
}

func (c *Collector) collectServerStats(totals *packetTotals) error {
	bs, err := c.exec.serverStats()
	if err != nil {
		return err
	}

	var found bool
	for line := range bytes.Lines(bs) {
		key, value, ok := bytes.Cut(line, []byte(":"))
		if !ok {
			continue
		}
		v, err := strconv.ParseInt(string(bytes.TrimSpace(value)), 10, 64)
		if err != nil {
			continue
		}
		switch string(bytes.TrimSpace(key)) {
		case "NTP packets received":
			totals.ntpReceived = float64(v)
		case "NTP packets dropped":
			totals.ntpDropped = float64(v)
		case "Command packets received":
			totals.commandReceived = float64(v)
		case "Command packets dropped":
			totals.commandDropped = float64(v)
		default:
			continue
		}
		found = true
	}

	if !found {
		return errors.New("no server stats metrics found in the response")
	}
	return nil
}
