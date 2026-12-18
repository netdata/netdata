// SPDX-License-Identifier: GPL-3.0-or-later

package hddtemp

import (
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
)

const (
	statusOK            = "ok"  // the disk reports its temperature
	statusError         = "err" // the daemon cannot open or read the disk
	statusNotApplicable = "na"  // S.M.A.R.T. is not available
	statusUnknown       = "unk" // S.M.A.R.T. data without a known temperature, or a value that is not a number
	statusNoSensor      = "nos" // the disk has no temperature sensor
	statusSleeping      = "slp" // the disk is in standby or asleep, and the daemon does not wake it
)

// statusByCode maps the codes that the daemon sends instead of a temperature.
var statusByCode = map[string]string{
	"ERR": statusError,
	"NA":  statusNotApplicable,
	"UNK": statusUnknown,
	"NOS": statusNoSensor,
	"SLP": statusSleeping,
}

type diskReading struct {
	model       string
	status      string
	temperature float64 // Celsius, NaN if the daemon sent no temperature
}

// parseResponse returns the readings by disk ID, and the paths it skipped because they give no disk ID. The response
// lists the path, model, temperature or status code, and unit of every disk, for example
// "|/dev/sda|Model A|31|C||/dev/sdb|Model B|SLP|*|".
//
// Format: https://github.com/guzu/hddtemp/blob/e16aed6d0145d7ad8b3308dd0b9199fc701c0417/src/daemon.c#L165
func parseResponse(response string) (readings map[string]*diskReading, skipped []string, err error) {
	var fields []string
	for field := range strings.SplitSeq(response, "|") {
		if field = strings.TrimSpace(field); field != "" {
			fields = append(fields, field)
		}
	}
	if len(fields) == 0 {
		return nil, nil, errors.New("the hddtemp daemon reports no disks")
	}
	if len(fields)%4 != 0 {
		return nil, nil, errors.New("invalid response from the hddtemp daemon")
	}

	readings = make(map[string]*diskReading)
	for disk := range slices.Chunk(fields, 4) {
		path, model, value, unit := disk[0], disk[1], disk[2], disk[3]

		id := diskID(path)
		if id == "" {
			skipped = append(skipped, path)
			continue
		}

		reading, ok := readings[id]
		if !ok {
			reading = &diskReading{
				model:       model,
				temperature: math.NaN(),
			}
			readings[id] = reading
		}
		reading.set(value, unit)
	}
	if len(readings) == 0 {
		return nil, nil, errors.New("the hddtemp daemon reports no disks with a device path")
	}

	return readings, skipped, nil
}

// diskID returns the last element of a device path, or an empty string if the path has no directory.
func diskID(path string) string {
	i := strings.LastIndexByte(path, '/')
	if i == -1 {
		return ""
	}
	return path[i+1:]
}

// set stores a temperature or a status code. A disk that the response lists twice keeps its last temperature, even if
// a status code follows it.
func (r *diskReading) set(value, unit string) {
	if status, ok := statusByCode[value]; ok {
		r.status = status
		return
	}

	temperature, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		r.status = statusUnknown
		return
	}
	if unit == "F" {
		temperature = (temperature - 32) * 5 / 9
	}
	r.status = statusOK
	r.temperature = float64(temperature)
}
