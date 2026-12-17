// SPDX-License-Identifier: GPL-3.0-or-later

package hddtemp

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

type diskStats struct {
	devPath     string
	model       string
	temperature string
	unit        string
}

type diskReading struct {
	status         string
	temperature    int64
	hasTemperature bool
}

// Check learns which charts to keep even if the first poll omits a disk or its temperature.
func (c *Collector) readDisks(ctx context.Context) (map[string]diskReading, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	msg, err := c.conn.queryHddTemp()
	if err != nil {
		return nil, fmt.Errorf("query hddtemp daemon: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	disks, err := parseHddTempMessage(msg)
	if err != nil {
		return nil, err
	}

	readings := make(map[string]diskReading, len(disks))
	for _, disk := range disks {
		id := getDiskID(disk)
		if id == "" {
			c.Debugf("cannot extract disk id from %q", disk.devPath)
			continue
		}

		// Repeated paths use the last status and the last numeric reading in this response.
		reading := readings[id]
		switch disk.temperature {
		case "NA", "UNK", "NOS", "SLP", "ERR":
			reading.status = strings.ToLower(disk.temperature)
		default:
			if v, ok := getTemperature(disk); ok {
				reading.status = "ok"
				reading.temperature = v
				reading.hasTemperature = true
			} else {
				reading.status = "unk"
			}
		}
		readings[id] = reading
		c.trackDisk(id, disk.model, reading.hasTemperature)
	}
	if len(readings) == 0 {
		return nil, errors.New("no metrics collected")
	}
	return readings, nil
}

func getDiskID(d diskStats) string {
	i := strings.LastIndexByte(d.devPath, '/')
	if i == -1 {
		return ""
	}
	return d.devPath[i+1:]
}

func getTemperature(d diskStats) (int64, bool) {
	v, err := strconv.ParseInt(d.temperature, 10, 64)
	if err != nil {
		return 0, false
	}
	if d.unit == "F" {
		v = (v - 32) * 5 / 9
	}
	return v, true
}

func parseHddTempMessage(msg string) ([]diskStats, error) {
	if msg == "" {
		return nil, errors.New("empty hddtemp message")
	}

	// https://github.com/guzu/hddtemp/blob/e16aed6d0145d7ad8b3308dd0b9199fc701c0417/src/daemon.c#L165
	parts := strings.Split(msg, "|")

	var i int
	// remove empty values
	for _, v := range parts {
		if v = strings.TrimSpace(v); v != "" {
			parts[i] = v
			i++
		}
	}
	parts = parts[:i]

	if len(parts) == 0 || len(parts)%4 != 0 {
		return nil, errors.New("invalid hddtemp output format")
	}

	disks := make([]diskStats, 0, len(parts)/4)

	for i := 0; i < len(parts); i += 4 {
		disks = append(disks, diskStats{
			devPath:     parts[i],
			model:       parts[i+1],
			temperature: parts[i+2],
			unit:        parts[i+3],
		})
	}

	return disks, nil
}
