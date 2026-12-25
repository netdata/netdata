// SPDX-License-Identifier: GPL-3.0-or-later

package ntpd

import (
	"math"
	"slices"
	"strconv"
)

// valueScale keeps six decimal places of a value in an integer. charts.yaml divides by the same factor.
const valueScale = 1_000_000

// The ntpd variables read for the system and for each peer. Their order is the order of the measure set fields.
var (
	systemFields = []string{
		"offset", "sys_jitter", "clk_jitter", "frequency", "clk_wander",
		"rootdelay", "rootdisp", "stratum", "tc", "mintc", "precision",
	}
	peerFields = []string{
		"offset", "delay", "dispersion", "jitter", "xleave", "rootdelay", "rootdisp",
		"stratum", "hmode", "pmode", "hpoll", "ppoll", "precision",
	}
)

// readings holds one scaled value per field. NaN is a gap: the variable is missing or not a number.
type readings []float64

func newReadings(fields int) readings {
	r := make(readings, fields)
	r.reset()
	return r
}

func (r readings) reset() {
	for i := range r {
		r[i] = math.NaN()
	}
}

func (r readings) measured() bool {
	return slices.ContainsFunc(r, func(v float64) bool { return !math.IsNaN(v) })
}

// update sets the readings of the fields that vars has as numbers and keeps the others. Associations sharing an
// address update the same readings, so each field keeps the last valid value.
func (r readings) update(fields []string, vars map[string]string) {
	for i, name := range fields {
		raw, ok := vars[name]
		if !ok {
			continue
		}
		v, err := strconv.ParseFloat(raw, 64)
		scaled := v * valueScale
		if err != nil || math.IsNaN(scaled) || math.IsInf(scaled, 0) {
			continue
		}
		r[i] = math.Trunc(scaled)
	}
}
